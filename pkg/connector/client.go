// mautrix-slack - A Matrix-Slack puppeting bridge.
// Copyright (C) 2024 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
	"go.mau.fi/util/exsync"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-slack/pkg/msgconv"
	"go.mau.fi/mautrix-slack/pkg/slackid"
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		"slack-not-logged-in":               "Please log in again",
		"slack-invalid-auth":                "Invalid credentials, please log in again",
		"slack-token-revoked":               "Your Slack session was signed out, please log in again",
		"slack-user-removed-from-team":      "You were removed from the Slack workspace",
		"slack-account-inactive":            "Your Slack account has been deactivated",
		"slack-team-disabled":               "The Slack workspace is no longer available",
		"slack-not-an-enterprise":           "Slack no longer accepts this session, please log in again",
		"slack-connection-error":            "Failed to connect to Slack, retrying",
		"slack-id-mismatch":                 "Unexpected internal error: got different user ID",
		"slack-rtm-disconnected":            "Disconnected from Slack",
		"slack-rtm-fatal-error":             "Failed to connect to Slack",
		"slack-rtm-error":                   "Unknown error from Slack",
		"slack-socketmode-error":            "Error in Slack socket mode connection",
		"slack-socketmode-connection-error": "Failed to connect to Slack",
	})
}

const slackMaxRetries = 5

const maxServerErrorConnectAttempts = 10

var slackHTTPClient = &http.Client{
	CheckRedirect: slackCheckRedirect,
}

func isSlackFileURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && (u.Host == "files.slack.com" || u.Host == "files-origin.slack.com")
}

func slackCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 || !isSlackFileURL(req.URL) {
		return nil
	}
	for _, prev := range via {
		if !isSlackFileURL(prev.URL) {
			return nil
		}
	}
	if auth := via[0].Header.Get("Authorization"); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if cookies := via[0].Header.Values("Cookie"); len(cookies) > 0 {
		req.Header["Cookie"] = slices.Clone(cookies)
	}
	return nil
}

func makeSlackClient(log *zerolog.Logger, token, cookieToken, appToken string) *slack.Client {
	options := []slack.Option{
		slack.OptionHTTPClient(slackHTTPClient),
		slack.OptionLog(slackgoZerolog{Logger: log.With().Str("component", "slackgo").Logger()}),
		slack.OptionDebug(log.GetLevel() == zerolog.TraceLevel),
		slack.OptionRetry(slackMaxRetries),
	}
	if cookieToken != "" {
		options = append(options, slack.OptionCookie("d", cookieToken))
	} else if appToken != "" {
		options = append(options, slack.OptionAppLevelToken(appToken))
	}
	return slack.New(token, options...)
}

func (s *SlackConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	teamID, userID := slackid.ParseUserLoginID(login.ID)
	meta := login.Metadata.(*slackid.UserLoginMetadata)
	var sc *SlackClient
	if meta.Token == "" {
		sc = &SlackClient{
			Main:            s,
			UserLogin:       login,
			UserID:          userID,
			TeamID:          teamID,
			dmChannelIDs:    exsync.NewSet[string](),
			starredChannels: exsync.NewSet[string](),

			nonAssistantThreads:      exsync.NewSet[string](),
			unpostedAssistantThreads: exsync.NewSet[string](),
		}
	} else {
		client := makeSlackClient(&login.Log, meta.Token, meta.CookieToken, meta.AppToken)
		sc = &SlackClient{
			Main:       s,
			UserLogin:  login,
			Client:     client,
			UserID:     userID,
			TeamID:     teamID,
			IsRealUser: strings.HasPrefix(meta.Token, "xoxs-") || strings.HasPrefix(meta.Token, "xoxc-"),

			chatInfoCache:          make(map[string]chatInfoCacheEntry),
			chatInfoFetchAttempted: make(map[string]bool),
			dmChannelIDs:           exsync.NewSet[string](),
			starredChannels:        exsync.NewSet[string](),
			lastReadCache:          make(map[string]string),
			userResyncQueue:        make(chan *bridgev2.Ghost, 16),
			fileCreatedListeners:   exsync.NewMap[string, chan struct{}](),

			nonAssistantThreads:      exsync.NewSet[string](),
			unpostedAssistantThreads: exsync.NewSet[string](),
		}
		if sc.IsRealUser {
			sc.RTM = client.NewRTM()
		} else {
			log := login.Log.With().Str("component", "slackgo socketmode").Logger()
			sc.SocketMode = socketmode.New(
				sc.Client,
				socketmode.OptionLog(slackgoZerolog{Logger: log}),
				socketmode.OptionDebug(log.GetLevel() == zerolog.TraceLevel),
			)
		}
	}
	teamPortalKey := sc.makeTeamPortalKey(teamID)
	var err error
	sc.TeamPortal, err = s.br.UnlockedGetPortalByKey(ctx, teamPortalKey, false)
	if err != nil {
		return fmt.Errorf("failed to get team portal: %w", err)
	}
	login.Client = sc
	return nil
}

type chatInfoCacheEntry struct {
	ts   time.Time
	data *slack.Channel
}

type userGroupCacheEntry struct {
	name      string
	users     []string
	expiresAt time.Time
}

type SlackClient struct {
	Main       *SlackConnector
	UserLogin  *bridgev2.UserLogin
	Client     *slack.Client
	RTM        *slack.RTM
	SocketMode *socketmode.Client
	UserID     string
	TeamID     string
	BootResp   *slack.ClientUserBootResponse
	TeamPortal *bridgev2.Portal
	IsRealUser bool
	Ghost      *bridgev2.Ghost

	stopConnection   atomic.Pointer[context.CancelFunc]
	userResyncQueue  chan *bridgev2.Ghost
	initialConnect   time.Time
	rtmHelloReceived atomic.Bool
	canAtChannel     atomic.Pointer[bool]

	fileCreatedListeners *exsync.Map[string, chan struct{}]

	chatInfoCache          map[string]chatInfoCacheEntry
	chatInfoFetchAttempted map[string]bool
	chatInfoCacheLock      sync.Mutex
	dmChannelIDs           *exsync.Set[string]
	starredChannels        *exsync.Set[string]
	userGroupInfoCache     map[string]*userGroupCacheEntry
	userGroupInfoCacheTS   time.Time
	userGroupBackoffUntil  time.Time
	userGroupInfoCacheLock sync.Mutex
	lastReadCache          map[string]string
	lastReadCacheLock      sync.Mutex
	missingEmojis          map[string]struct{}
	missingEmojisReset     time.Time

	nonAssistantThreads      *exsync.Set[string]
	unpostedAssistantThreads *exsync.Set[string]
}

var (
	_ bridgev2.NetworkAPI                        = (*SlackClient)(nil)
	_ bridgev2.MatrixSendErrorHandlingNetworkAPI = (*SlackClient)(nil)
	_ msgconv.SlackClientProvider                = (*SlackClient)(nil)
	_ status.BridgeStateFiller                   = (*SlackClient)(nil)
)

var dmConversationTypes = []string{"mpim", "im"}

const maxSlackPaginationPages = 1000

func slackPageLimit(unlimited bool, remaining int) int {
	const maxPage = 200
	if unlimited || remaining > maxPage {
		return maxPage
	}
	return remaining
}

func (s *SlackClient) GetClient() *slack.Client {
	return s.Client
}

func (s *SlackClient) isEnterprise() bool {
	return strings.HasPrefix(s.TeamID, "E")
}

func (s *SlackClient) sendConnectionErrorState(err error) {
	s.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateTransientDisconnect,
		Error:      "slack-connection-error",
		Info:       map[string]any{"go_error": err.Error()},
	})
}

func (s *SlackClient) handleConnectError(ctx context.Context, err error, attempt int) (retry bool) {
	if ctx.Err() != nil {
		return false
	}
	zerolog.Ctx(ctx).Err(err).Msg("Failed to connect to Slack")
	switch slackAPIErrorCode(err) {
	case "invalid_auth", "not_authed":
		s.invalidateSession(ctx, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "slack-invalid-auth",
		})
	case "token_revoked", "token_expired":
		s.invalidateSession(ctx, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "slack-token-revoked",
		})
	case "account_inactive":
		s.disconnectUntilRestart("slack-account-inactive")
	case "team_disabled":
		s.disconnectUntilRestart("slack-team-disabled")
	case "user_removed_from_team":
		s.disconnectUntilRestart("slack-user-removed-from-team")
	case "not_an_enterprise":
		s.Disconnect()
		s.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "slack-not-an-enterprise",
			Info:       map[string]any{"go_error": err.Error()},
		})
	case "", "ratelimited", "service_unavailable", "request_timeout":
		s.sendConnectionErrorState(err)
		return true
	case "internal_error", "fatal_error":
		if attempt < maxServerErrorConnectAttempts {
			s.sendConnectionErrorState(err)
			return true
		}
		fallthrough
	default:
		s.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      "slack-unknown-fetch-error",
			Message:    "Unknown error from Slack",
			Info:       map[string]any{"go_error": err.Error()},
		})
	}
	return false
}

func connectRetryDelay(attempt int, err error) time.Duration {
	maxDelay := min(2*time.Second<<min(attempt, 8), 5*time.Minute)
	delay := maxDelay/2 + rand.N(maxDelay/2)
	var rateErr *slack.RateLimitedError
	if errors.As(err, &rateErr) {
		delay = max(delay, rateErr.RetryAfter)
	}
	return delay
}

func (s *SlackClient) Connect(ctx context.Context) {
	if s.Client == nil {
		s.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "slack-not-logged-in",
		})
		return
	}
	bootCtx, cancel := context.WithCancel(ctx)
	if oldCancel := s.stopConnection.Swap(&cancel); oldCancel != nil {
		(*oldCancel)()
	}
	bootResp, err := s.boot(bootCtx, s.Client)
	if err == nil {
		s.connectAfterBoot(ctx, &cancel, bootResp)
	} else if s.handleConnectError(bootCtx, err, 0) {
		go s.retryConnect(ctx, bootCtx, &cancel, s.Client, err)
	} else {
		cancel()
	}
}

func (s *SlackClient) retryConnect(ctx, bootCtx context.Context, cancel *context.CancelFunc, client *slack.Client, err error) {
	for attempt := 0; ; attempt++ {
		delay := connectRetryDelay(attempt, err)
		zerolog.Ctx(ctx).Debug().
			Int("attempt_num", attempt+1).
			Stringer("delay", delay).
			Msg("Retrying Slack connection after delay")
		select {
		case <-time.After(delay):
		case <-bootCtx.Done():
			return
		}
		var bootResp *slack.ClientUserBootResponse
		bootResp, err = s.boot(bootCtx, client)
		if err == nil {
			s.connectAfterBoot(ctx, cancel, bootResp)
			return
		} else if !s.handleConnectError(bootCtx, err, attempt+1) {
			(*cancel)()
			return
		}
	}
}

func (s *SlackClient) boot(ctx context.Context, client *slack.Client) (*slack.ClientUserBootResponse, error) {
	if s.IsRealUser {
		err := client.FetchVersionData(ctx)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch version data")
		}
		// TODO do actual warm boots by saving last received ts somewhere
		return client.ClientUserBootContext(ctx, time.Time{})
	}
	teamResp, err := client.GetTeamInfoContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch team info: %w", err)
	}
	userResp, err := client.GetUserInfoContext(ctx, s.UserID)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch user info: %w", err)
	}
	return &slack.ClientUserBootResponse{
		Self: *userResp,
		Team: slack.BootTeam{
			TeamInfo: *teamResp,
		},
	}, nil
}

func (s *SlackClient) connectAfterBoot(ctx context.Context, bootCancel *context.CancelFunc, bootResp *slack.ClientUserBootResponse) {
	err := s.connect(ctx, bootCancel, bootResp)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to connect")
		s.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      "slack-unknown-connect-error",
			Message:    "Unknown error from Slack",
			Info:       map[string]any{"go_error": err.Error()},
		})
	}
}

func (s *SlackClient) connect(ctx context.Context, bootCancel *context.CancelFunc, bootResp *slack.ClientUserBootResponse) error {
	s.initialConnect = time.Now()
	s.rtmHelloReceived.Store(false)
	s.BootResp = bootResp
	s.starredChannels.ReplaceAll(exsync.NewSetWithItems(bootResp.Starred))
	if s.IsRealUser {
		perms, err := s.Client.GetPermissionsContext(ctx, s.TeamID, slack.GetPermissionsParameters{
			UserID:      s.UserID,
			Permissions: []string{slack.PermissionCanAtChannel},
		})
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to fetch @channel permission")
		} else {
			s.canAtChannel.Store(ptr.Ptr(slices.Contains(perms.Allowed, slack.PermissionCanAtChannel)))
		}
	}
	if s.Main.Config.DMOnly {
		for idx := range bootResp.IMs {
			s.addDMChannel(&bootResp.IMs[idx].Channel)
		}
	}
	err := s.syncTeamPortal(ctx)
	if err != nil {
		return err
	}
	ghost, err := s.Main.br.GetGhostByID(ctx, slackid.MakeUserID(s.TeamID, s.UserID))
	if err != nil {
		return fmt.Errorf("failed to get own ghost: %w", err)
	}
	ghost.UpdateInfo(ctx, s.wrapUserInfo(s.UserID, &s.BootResp.Self, nil, ghost))
	s.UserLogin.RemoteProfile = status.RemoteProfile{
		Phone:  s.BootResp.Self.Profile.Phone,
		Email:  s.BootResp.Self.Profile.Email,
		Name:   ghost.Name,
		Avatar: ghost.AvatarMXC,
	}
	s.Ghost = ghost
	var prefetchedChannels []*slack.Channel
	prefetched := false
	if s.Main.Config.DMOnly {
		var prefetchErr error
		prefetchedChannels, prefetchErr = s.fetchConversationsForSync(ctx, dmConversationTypes)
		prefetched = prefetchErr == nil
		if prefetchErr != nil {
			zerolog.Ctx(ctx).Warn().Err(prefetchErr).Msg("Failed to discover DM conversations before connecting")
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	if !s.stopConnection.CompareAndSwap(bootCancel, &cancel) {
		zerolog.Ctx(ctx).Debug().Msg("Connection was stopped or replaced while booting")
		cancel()
		return nil
	}
	if bootCancel != nil {
		(*bootCancel)()
	}
	if s.IsRealUser {
		rtm := s.RTM
		if rtm == nil {
			cancel()
			return nil
		}
		go s.consumeRTMEvents(ctx, rtm)
		// TODO switch RTM to coder/websocket and pass the context there
		go rtm.ManageConnection()
		go s.resyncUsers(ctx)
	} else {
		go s.consumeSocketModeEvents(ctx)
		go s.runSocketMode(ctx, cancel)
	}
	go s.SyncEmojis(ctx)
	go s.syncChannels(ctx, prefetchedChannels, prefetched)
	return nil
}

func (s *SlackClient) GetSpaceRoom() id.RoomID {
	return s.TeamPortal.MXID
}

func (s *SlackClient) consumeRTMEvents(ctx context.Context, rtm *slack.RTM) {
	eventChan := rtm.IncomingEvents
	for {
		select {
		case <-ctx.Done():
			return
		case evt := <-eventChan:
			s.HandleSlackEvent(ctx, evt.Data)
		}
	}
}

func (s *SlackClient) consumeSocketModeEvents(ctx context.Context) {
	eventChan := s.SocketMode.Events
	for {
		select {
		case <-ctx.Done():
			return
		case evt := <-eventChan:
			s.HandleSocketModeEvent(ctx, evt)
		}
	}
}

func (s *SlackClient) resyncUsers(ctx context.Context) {
	ctx = s.UserLogin.Log.With().Str("component", "user resync loop").Logger().WithContext(ctx)
	const resyncWait = 30 * time.Second
	const shortResyncWait = 1 * time.Second
	forceShortWait := false
	for {
		var entry *bridgev2.Ghost
		select {
		case entry = <-s.userResyncQueue:
		case <-ctx.Done():
			return
		}
		_, userID := slackid.ParseUserID(entry.ID)
		entries := map[string]*bridgev2.Ghost{userID: entry}
		var timer *time.Timer
		if entry.Name == "" || forceShortWait {
			forceShortWait = true
			timer = time.NewTimer(shortResyncWait)
		} else {
			timer = time.NewTimer(resyncWait)
		}
	CollectLoop:
		for {
			select {
			case entry = <-s.userResyncQueue:
				_, userID = slackid.ParseUserID(entry.ID)
				entries[userID] = entry
				if entry.Name == "" || forceShortWait {
					forceShortWait = true
					timer.Reset(shortResyncWait)
				} else {
					timer.Reset(resyncWait)
				}
			case <-ctx.Done():
				return
			case <-timer.C:
				break CollectLoop
			}
		}
		go s.syncManyUsers(ctx, entries)
		forceShortWait = false
	}
}

func (s *SlackClient) runSocketMode(ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	log := zerolog.Ctx(ctx)
	for ctx.Err() == nil {
		err := s.SocketMode.RunContext(ctx)
		//lint:ignore SA4023 -
		if err != nil {
			log.Err(err).Msg("Error in socket mode connection")
			s.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      "slack-socketmode-error",
				Info:       map[string]any{"go_error": err.Error()},
			})
			time.Sleep(10 * time.Second)
		} else {
			log.Info().Msg("Socket disconnected without error")
			return
		}
	}
}

func (s *SlackClient) syncTeamPortal(ctx context.Context) error {
	info := s.getTeamInfo()
	if s.TeamPortal.MXID == "" {
		err := s.TeamPortal.CreateMatrixRoom(ctx, s.UserLogin, info)
		if err != nil {
			return err
		}
	} else {
		s.TeamPortal.UpdateInfo(ctx, info, s.UserLogin, nil, time.Time{})
	}
	return nil
}

func (s *SlackClient) setLastReadCache(channelID, ts string) (prev string) {
	s.lastReadCacheLock.Lock()
	prev = s.lastReadCache[channelID]
	s.lastReadCache[channelID] = ts
	s.lastReadCacheLock.Unlock()
	return
}

func (s *SlackClient) getLastReadCache(channelID string) string {
	s.lastReadCacheLock.Lock()
	defer s.lastReadCacheLock.Unlock()
	return s.lastReadCache[channelID]
}

func (s *SlackClient) addDMChannel(channel *slack.Channel) {
	if channel == nil || (!channel.IsIM && !channel.IsMpIM) {
		return
	}
	s.addDMChannelIDUnchecked(channel.ID)
}

// addDMChannelIDUnchecked stores IDs from data that does not contain the IsIM
// or IsMpIM fields. IMCreatedEvent calls this function, but isDMChannel accepts
// all D-prefixed IDs without a lookup in dmChannelIDs.
func (s *SlackClient) addDMChannelIDUnchecked(channelID string) {
	if channelID != "" {
		s.dmChannelIDs.Add(channelID)
	}
}

// These sources add IDs to the DM channel set:
//
//	IMs in the boot response ---------------------.
//	IMs and MPIMs from conversations.list --------+
//	im_created data ------------------------------+--> dmChannelIDs --> isDMChannel --> wrapEvent
//	channel_joined or group_joined data ----------+
//	CreateGroup response -------------------------'
//	ID that starts with D ---------------------------------------^ (does not use dmChannelIDs)
//
// conversations.list is the only source for MPIMs that existed before the
// connection. If dmChannelIDs does not contain an MPIM, isDMChannel returns
// false. As a result, wrapEvent discards events for the MPIM.
func (s *SlackClient) isDMChannel(channelID string) bool {
	if !s.Main.Config.DMOnly || strings.HasPrefix(channelID, "D") {
		return true
	}
	return s.dmChannelIDs.Has(channelID)
}

func (s *SlackClient) getLatestMessageIDs(ctx context.Context) map[string]string {
	if !s.IsRealUser {
		return nil
	}
	log := zerolog.Ctx(ctx)
	clientCounts, err := s.Client.ClientCountsContext(ctx, &slack.ClientCountsParams{
		ThreadCountsByChannel: true,
		OrgWideAware:          true,
		IncludeFileChannels:   true,
	})
	if err != nil {
		log.Err(err).Msg("Failed to fetch client counts")
		return nil
	}
	latestMessageIDs := make(map[string]string, len(clientCounts.Channels)+len(clientCounts.MpIMs)+len(clientCounts.IMs))
	lastReadCache := make(map[string]string, len(clientCounts.Channels)+len(clientCounts.MpIMs)+len(clientCounts.IMs))
	for _, ch := range clientCounts.Channels {
		latestMessageIDs[ch.ID] = ch.Latest
		lastReadCache[ch.ID] = ch.LastRead
	}
	for _, ch := range clientCounts.MpIMs {
		latestMessageIDs[ch.ID] = ch.Latest
		lastReadCache[ch.ID] = ch.LastRead
	}
	for _, ch := range clientCounts.IMs {
		latestMessageIDs[ch.ID] = ch.Latest
		lastReadCache[ch.ID] = ch.LastRead
	}
	s.lastReadCacheLock.Lock()
	s.lastReadCache = lastReadCache
	s.lastReadCacheLock.Unlock()
	return latestMessageIDs
}

func (s *SlackClient) fetchConversationsForSync(ctx context.Context, conversationTypes []string) ([]*slack.Channel, error) {
	cli := s.Client
	if cli == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	log := zerolog.Ctx(ctx)
	unlimited := s.Main.Config.DMOnly || s.Main.Config.Backfill.ConversationCount < 0
	remaining := s.Main.Config.Backfill.ConversationCount
	channels := make([]*slack.Channel, 0)
	var cursor string
	pages := 0
	log.Debug().Bool("unlimited", unlimited).Int("remaining", remaining).Msg("Fetching conversation list for sync")
	for (unlimited || remaining > 0) && pages < maxSlackPaginationPages {
		pages++
		channelsChunk, nextCursor, err := cli.GetConversationsForUserContext(ctx, &slack.GetConversationsForUserParameters{
			Types:  conversationTypes,
			Limit:  slackPageLimit(unlimited, remaining),
			Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		log.Debug().Int("chunk_size", len(channelsChunk)).Msg("Fetched chunk of conversations")
		for idx := range channelsChunk {
			channel := &channelsChunk[idx]
			s.addDMChannel(channel)
			channels = append(channels, channel)
		}
		if nextCursor == "" {
			cursor = ""
			break
		}
		remaining -= len(channelsChunk)
		cursor = nextCursor
	}
	if cursor != "" && pages >= maxSlackPaginationPages && (unlimited || remaining > 0) {
		return nil, fmt.Errorf("conversation pagination exceeded %d pages", maxSlackPaginationPages)
	}
	return channels, nil
}

func (s *SlackClient) syncChannels(ctx context.Context, channels []*slack.Channel, prefetched bool) {
	log := zerolog.Ctx(ctx)
	latestMessageIDs := s.getLatestMessageIDs(ctx)
	userPortals, err := s.UserLogin.Bridge.DB.UserPortal.GetAllForLogin(ctx, s.UserLogin.UserLogin)
	if err != nil {
		log.Err(err).Msg("Failed to fetch user portals")
		return
	}
	existingPortals := make(map[networkid.PortalKey]struct{}, len(userPortals))
	for _, up := range userPortals {
		existingPortals[up.Portal] = struct{}{}
	}
	if !prefetched {
		token := s.UserLogin.Metadata.(*slackid.UserLoginMetadata).Token
		if !s.Main.Config.DMOnly && s.IsRealUser && (strings.HasPrefix(token, "xoxs-") || s.Main.Config.Backfill.ConversationCount == -1) {
			for _, ch := range s.BootResp.Channels {
				ch.IsMember = true
				channels = append(channels, &ch.Channel)
			}
			for _, ch := range s.BootResp.IMs {
				ch.IsMember = true
				channels = append(channels, &ch.Channel)
			}
			log.Debug().Int("channel_count", len(channels)).Msg("Using channels from boot response for sync")
		} else {
			conversationTypes := []string{"public_channel", "private_channel", "mpim", "im"}
			if s.Main.Config.DMOnly {
				conversationTypes = dmConversationTypes
			}
			channels, err = s.fetchConversationsForSync(ctx, conversationTypes)
			if err != nil {
				log.Err(err).Msg("Failed to fetch conversations for sync")
				return
			}
		}
	}
	if latestMessageIDs != nil {
		slices.SortFunc(channels, func(a, b *slack.Channel) int {
			return cmp.Compare(latestMessageIDs[a.ID], latestMessageIDs[b.ID])
		})
	}
	needsChannelInfoFetch := !s.IsRealUser || latestMessageIDs == nil
	for _, ch := range channels {
		portalKey := s.makePortalKey(ch)
		delete(existingPortals, portalKey)
		var latestMessageID string
		var hasCounts bool
		if needsChannelInfoFetch {
			channelID := ch.ID
			ch, err = s.fetchChatInfoWithCache(ctx, channelID, false)
			if err != nil {
				log.Err(err).Str("channel_id", channelID).Msg("Failed to fetch channel info")
				continue
			}
			hasCounts = ch.Latest != nil
			if hasCounts {
				latestMessageID = ch.Latest.Timestamp
			}
		} else {
			latestMessageID, hasCounts = latestMessageIDs[ch.ID]
		}
		// TODO fetch latest message from channel info when using bot account?
		s.Main.br.QueueRemoteEvent(s.UserLogin, s.wrapChatResync(simplevent.EventMeta{
			PortalKey:    portalKey,
			CreatePortal: hasCounts || (!ch.IsIM && !ch.IsMpIM),
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.
					Str("event_ts", "").
					Object("portal_key", portalKey).
					Str("slack_latest_message_id", latestMessageID)
			},
		}, latestMessageID, ch, false))
	}
	for portalKey := range existingPortals {
		if ctx.Err() != nil {
			return
		}
		s.queueCatchUpResync(portalKey, latestMessageIDs)
		s.repairArchivedPowerLevels(ctx, portalKey)
	}
}

func (s *SlackClient) queueCatchUpResync(portalKey networkid.PortalKey, latestMessageIDs map[string]string) {
	_, channelID := slackid.ParsePortalID(portalKey.ID)
	if channelID == "" {
		return
	}
	latestMessageID, ok := latestMessageIDs[channelID]
	if !ok {
		// TODO delete portal if it's actually gone?
		return
	}
	s.UserLogin.QueueRemoteEvent(s.wrapChatResync(simplevent.EventMeta{
		PortalKey: portalKey,
		LogContext: func(c zerolog.Context) zerolog.Context {
			return c.Str("event_ts", "")
		},
	}, latestMessageID, nil, false))
}

func (s *SlackClient) catchUpAfterReconnect(ctx context.Context) {
	log := zerolog.Ctx(ctx).With().Str("action", "reconnect catch-up").Logger()
	ctx = log.WithContext(ctx)
	latestMessageIDs := s.getLatestMessageIDs(ctx)
	if latestMessageIDs == nil {
		return
	}
	userPortals, err := s.UserLogin.Bridge.DB.UserPortal.GetAllForLogin(ctx, s.UserLogin.UserLogin)
	if err != nil {
		log.Err(err).Msg("Failed to fetch user portals")
		return
	}
	log.Debug().Int("portal_count", len(userPortals)).Msg("Checking portals for messages missed during reconnect")
	for _, up := range userPortals {
		s.queueCatchUpResync(up.Portal, latestMessageIDs)
	}
}

func (s *SlackClient) Disconnect() {
	s.disconnect()
	s.Client = nil
}

func (s *SlackClient) disconnect() {
	if rtm := s.RTM; rtm != nil {
		err := rtm.Disconnect()
		if err != nil {
			s.UserLogin.Log.Debug().Err(err).Msg("Failed to disconnect RTM")
		}
		s.RTM = nil
	}
	if cancel := s.stopConnection.Swap(nil); cancel != nil {
		(*cancel)()
	}
}

func (s *SlackClient) IsLoggedIn() bool {
	return s.Client != nil
}

func (s *SlackClient) LogoutRemote(ctx context.Context) {
	s.disconnect()
	if s.IsRealUser {
		if cli := s.Client; cli != nil {
			_, err := cli.SendAuthSignoutContext(ctx)
			if err != nil {
				s.UserLogin.Log.Err(err).Msg("Failed to send sign out request to Slack")
			}
		}
	}
	s.Client = nil
	meta := s.UserLogin.Metadata.(*slackid.UserLoginMetadata)
	meta.Token = ""
	meta.CookieToken = ""
	meta.AppToken = ""
}

func (s *SlackClient) invalidateSession(ctx context.Context, state status.BridgeState) {
	meta := s.UserLogin.Metadata.(*slackid.UserLoginMetadata)
	meta.Token = ""
	meta.CookieToken = ""
	err := s.UserLogin.Save(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save user login after invalidating session")
	}
	s.Disconnect()
	s.UserLogin.BridgeState.Send(state)
}

func (s *SlackClient) disconnectUntilRestart(code status.BridgeStateErrorCode) {
	s.Disconnect()
	s.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateBadCredentials,
		Error:      code,
		UserAction: status.UserActionRestart,
	})
}

func (s *SlackClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return slackid.UserIDToUserLoginID(userID) == s.UserLogin.ID
}

func (s *SlackClient) FillBridgeState(state status.BridgeState) status.BridgeState {
	if state.Info == nil {
		state.Info = make(map[string]any)
	}
	state.Info["slack_user_id"] = s.UserID
	state.Info["slack_team_id"] = s.TeamID
	state.Info["real_login_id"] = s.UserLogin.ID
	return state
}
