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
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"github.com/slack-go/slack"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-slack/pkg/slackid"
)

const ChatInfoCacheExpiry = 1 * time.Hour
const slackbotUserID = "USLACKBOT"

var errChatInfoAlreadyAttempted = errors.New("chat info fetch already attempted")

func (s *SlackClient) invalidateChatInfoCache(channelID string) {
	s.chatInfoCacheLock.Lock()
	defer s.chatInfoCacheLock.Unlock()
	delete(s.chatInfoCache, channelID)
}

func (s *SlackClient) fetchChatInfoWithCache(ctx context.Context, channelID string, onlyIfNotAttempted bool) (*slack.Channel, error) {
	s.chatInfoCacheLock.Lock()
	defer s.chatInfoCacheLock.Unlock()
	if cached, ok := s.chatInfoCache[channelID]; ok && time.Since(cached.ts) < ChatInfoCacheExpiry {
		return cached.data, nil
	} else if onlyIfNotAttempted && s.chatInfoFetchAttempted[channelID] {
		if ok {
			return cached.data, nil
		}
		return nil, fmt.Errorf("%w for channel %s", errChatInfoAlreadyAttempted, channelID)
	}
	zerolog.Ctx(ctx).Debug().Str("channel_id", channelID).Msg("Fetching channel info")
	info, err := s.Client.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{
		ChannelID:         channelID,
		IncludeLocale:     true,
		IncludeNumMembers: true,
	})
	s.chatInfoFetchAttempted[channelID] = true
	if err != nil {
		return nil, err
	}
	zerolog.Ctx(ctx).Trace().Any("info", info).Msg("Fetched channel info")
	s.chatInfoCache[channelID] = chatInfoCacheEntry{
		ts:   time.Now(),
		data: info,
	}
	return info, nil
}

func (s *SlackClient) GetChannelInfoForMention(ctx context.Context, channelID string) (string, *bridgev2.Portal, error) {
	info, err := s.fetchChatInfoWithCache(ctx, channelID, true)
	if errors.Is(err, errChatInfoAlreadyAttempted) {
		return "", nil, nil
	} else if err != nil {
		return "", nil, err
	}
	portal, err := s.UserLogin.Bridge.GetPortalByKey(ctx, s.makePortalKey(info))
	if err != nil {
		return "", nil, fmt.Errorf("failed to get portal for channel %s: %w", channelID, err)
	}
	//portal.UpdateInfo(ctx, s.wrapChatInfo(ctx, info, false), s.UserLogin, nil, time.Time{})
	switch {
	case info.IsMpIM && (info.Properties == nil || !info.Properties.HasCustomMpdmName):
		name, err := s.generateGroupDMName(ctx, info.Members)
		return name, portal, err
	case info.IsIM:
		ghost, err := s.UserLogin.Bridge.GetGhostByID(ctx, slackid.MakeUserID(s.TeamID, info.User))
		if err != nil {
			return "", portal, err
		}
		ghost.UpdateInfoIfNecessary(ctx, s.UserLogin, bridgev2.RemoteEventUnknown)
		if info.User != s.UserID {
			return ghost.Name, portal, nil
		}
		selfChat := *info
		selfChat.Name = ghost.Name
		return s.formatChannelName(&selfChat), portal, nil
	default:
		return s.formatChannelName(info), portal, nil
	}
}

const userGroupInfoCacheExpiry = 8 * time.Hour
const userGroupInfoRetryInterval = 15 * time.Minute
const maxUserGroupCacheSize = 512

func isAccountUserGroupError(err error) bool {
	switch slackAPIErrorCode(err) {
	case "missing_scope", "access_denied", "no_permission", "enterprise_is_restricted", "user_is_restricted":
		return true
	default:
		return false
	}
}

func isPermanentUserGroupListError(err error) bool {
	if isAccountUserGroupError(err) {
		return true
	}
	switch slackAPIErrorCode(err) {
	case "invalid_arguments", "missing_argument":
		return true
	default:
		return false
	}
}

func (s *SlackClient) setUserGroupCacheEntry(userGroupID, name string, users []string, ttl time.Duration) *userGroupCacheEntry {
	now := time.Now()
	if s.userGroupInfoCache == nil {
		s.userGroupInfoCache = make(map[string]*userGroupCacheEntry)
	} else {
		for id, existing := range s.userGroupInfoCache {
			if !now.Before(existing.expiresAt) {
				delete(s.userGroupInfoCache, id)
			}
		}
		if _, exists := s.userGroupInfoCache[userGroupID]; !exists && len(s.userGroupInfoCache) >= maxUserGroupCacheSize {
			clear(s.userGroupInfoCache)
		}
	}
	entry := &userGroupCacheEntry{
		name:      name,
		users:     users,
		expiresAt: now.Add(ttl),
	}
	s.userGroupInfoCache[userGroupID] = entry
	return entry
}

func (s *SlackClient) GetUserGroupInfoForMention(ctx context.Context, userGroupID string) (name string, users []string, err error) {
	s.userGroupInfoCacheLock.Lock()
	defer s.userGroupInfoCacheLock.Unlock()

	name = userGroupID
	if userGroupID == "" {
		return
	}
	if s.IsRealUser && s.isEnterprise() {
		entry := s.userGroupInfoCache[userGroupID]
		if entry != nil && time.Now().Before(entry.expiresAt) {
			return entry.name, entry.users, nil
		}
		if time.Now().Before(s.userGroupBackoffUntil) {
			return
		}
		if err = ctx.Err(); err != nil {
			return
		}
		var groups []slack.UserGroup
		groups, err = s.Client.GetSubteamInfoContext(
			ctx,
			userGroupID,
			slack.GetUserGroupsOptionIncludeDisabled(true),
			slack.GetUserGroupsOptionIncludeUsers(true),
		)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			errCode := slackAPIErrorCode(err)
			if errCode == "subteam_not_found" {
				s.setUserGroupCacheEntry(userGroupID, userGroupID, nil, userGroupInfoCacheExpiry)
				return userGroupID, nil, nil
			}
			if isAccountUserGroupError(err) {
				s.userGroupBackoffUntil = time.Now().Add(24 * time.Hour)
			} else if errCode == "invalid_arguments" {
				s.setUserGroupCacheEntry(userGroupID, userGroupID, nil, userGroupInfoCacheExpiry)
			} else if entry != nil {
				entry.expiresAt = time.Now().Add(userGroupInfoRetryInterval)
				return entry.name, entry.users, err
			} else {
				s.setUserGroupCacheEntry(userGroupID, userGroupID, nil, userGroupInfoRetryInterval)
			}
			return
		}
		for _, group := range groups {
			resolved := s.setUserGroupCacheEntry(group.ID, cmp.Or(group.Handle, group.ID), group.Users, userGroupInfoCacheExpiry)
			if group.ID == userGroupID {
				entry = resolved
			}
		}
		if entry == nil || !time.Now().Before(entry.expiresAt) {
			s.setUserGroupCacheEntry(userGroupID, userGroupID, nil, userGroupInfoCacheExpiry)
			return
		}
		return entry.name, entry.users, nil
	}

	entry, found := s.userGroupInfoCache[userGroupID]
	cacheExpired := time.Since(s.userGroupInfoCacheTS) >= userGroupInfoCacheExpiry
	canRetry := time.Since(s.userGroupInfoCacheTS) >= userGroupInfoRetryInterval && !time.Now().Before(s.userGroupBackoffUntil)
	if (!found || cacheExpired) && canRetry {
		if err = ctx.Err(); err != nil {
			return
		}
		s.userGroupInfoCacheTS = time.Now()
		opts := []slack.GetUserGroupsOption{
			slack.GetUserGroupsOptionIncludeDisabled(true),
			slack.GetUserGroupsOptionIncludeUsers(true),
		}
		if !s.isEnterprise() {
			opts = append(opts, slack.GetUserGroupsOptionTeamID(s.TeamID))
		}
		var groups []slack.UserGroup
		groups, err = s.Client.GetUserGroupsContext(ctx, opts...)
		if err != nil {
			if isPermanentUserGroupListError(err) {
				s.userGroupBackoffUntil = time.Now().Add(24 * time.Hour)
			}
			return
		}
		cache := make(map[string]*userGroupCacheEntry, len(groups))
		for _, group := range groups {
			cache[group.ID] = &userGroupCacheEntry{
				name:  cmp.Or(group.Handle, group.ID),
				users: group.Users,
			}
		}
		s.userGroupInfoCache = cache
		entry = cache[userGroupID]
	}
	if entry == nil {
		return
	}
	return entry.name, entry.users, nil
}

func (s *SlackClient) fetchChannelMembers(ctx context.Context, channelID string, limit int) (output map[networkid.UserID]bridgev2.ChatMember) {
	var cursor string
	pages := 0
	output = make(map[networkid.UserID]bridgev2.ChatMember)
	useEdgeAPI := s.IsRealUser && s.isEnterprise()
	for limit > 0 && pages < maxSlackPaginationPages {
		pages++
		chunkLimit := slackPageLimit(false, limit)
		if useEdgeAPI {
			resp, err := s.Client.GetUsersListCacheContext(ctx, s.TeamID, slack.GetCachedUsersListParameters{
				Channels:                []string{channelID},
				Filter:                  "everyone",
				Count:                   chunkLimit,
				Marker:                  cursor,
				IncludeProfileOnlyUsers: true,
			})
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get channel members")
				break
			}
			for _, user := range resp.Results {
				if user == nil || user.ID == "" {
					continue
				}
				evtSender := s.makeEventSender(user.ID)
				output[evtSender.Sender] = bridgev2.ChatMember{EventSender: evtSender}
			}
			limit -= len(resp.Results)
			if resp.NextMarker == "" || resp.NextMarker == cursor {
				cursor = ""
				break
			}
			cursor = resp.NextMarker
			continue
		}
		membersChunk, nextCursor, err := s.Client.GetUsersInConversationContext(ctx, &slack.GetUsersInConversationParameters{
			ChannelID: channelID,
			Limit:     chunkLimit,
			Cursor:    cursor,
		})
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to get channel members")
			break
		}
		for _, member := range membersChunk {
			evtSender := s.makeEventSender(member)
			output[evtSender.Sender] = bridgev2.ChatMember{EventSender: evtSender}
		}
		limit -= len(membersChunk)
		if nextCursor == "" || nextCursor == cursor {
			cursor = ""
			break
		}
		cursor = nextCursor
	}
	if cursor != "" && limit > 0 && pages >= maxSlackPaginationPages {
		zerolog.Ctx(ctx).Warn().Str("channel_id", channelID).Int("page_limit", maxSlackPaginationPages).
			Msg("Stopped fetching channel members after reaching pagination page limit")
	}
	return
}

func compareStringFold(a, b string) int {
	for {
		if a == "" {
			if b == "" {
				return 0
			}
			return -1
		} else if b == "" {
			return 1
		}
		aRune, aSize := utf8.DecodeRuneInString(a)
		bRune, bSize := utf8.DecodeRuneInString(b)

		aLower := unicode.ToLower(aRune)
		bLower := unicode.ToLower(bRune)
		if aLower < bLower {
			return -1
		} else if aLower > bLower {
			return 1
		}
		a = a[aSize:]
		b = b[bSize:]
	}
}

func (s *SlackClient) generateGroupDMName(ctx context.Context, members []string) (string, error) {
	ghostNames := make([]string, 0, len(members))
	for _, member := range members {
		if member == s.UserID {
			continue
		}
		ghost, err := s.UserLogin.Bridge.GetGhostByID(ctx, slackid.MakeUserID(s.TeamID, member))
		if err != nil {
			return "", err
		}
		ghost.UpdateInfoIfNecessary(ctx, s.UserLogin, bridgev2.RemoteEventUnknown)
		if ghost.Name != "" {
			ghostNames = append(ghostNames, ghost.Name)
		}
	}
	slices.SortFunc(ghostNames, compareStringFold)
	return strings.Join(ghostNames, ", "), nil
}

func (s *SlackClient) generateMemberList(ctx context.Context, info *slack.Channel, fetchList bool) (members bridgev2.ChatMemberList) {
	selfUserID := slackid.MakeUserID(s.TeamID, s.UserID)
	if !fetchList {
		return bridgev2.ChatMemberList{
			IsFull:           false,
			TotalMemberCount: info.NumMembers,
			MemberMap: map[networkid.UserID]bridgev2.ChatMember{
				selfUserID: {EventSender: s.makeEventSender(s.UserID)},
			},
		}
	}
	members.MemberMap = s.fetchChannelMembers(ctx, info.ID, s.Main.Config.ParticipantSyncCount)
	if _, hasSelf := members.MemberMap[selfUserID]; !hasSelf && info.IsMember {
		members.MemberMap[selfUserID] = bridgev2.ChatMember{EventSender: s.makeEventSender(s.UserID)}
	}
	members.IsFull = info.NumMembers > 0 && len(members.MemberMap) >= info.NumMembers
	return
}

func (s *SlackClient) wrapChatInfo(ctx context.Context, info *slack.Channel, isNew bool) (*bridgev2.ChatInfo, error) {
	var members bridgev2.ChatMemberList
	var avatar *bridgev2.Avatar
	var roomType database.RoomType
	var err error
	var extraUpdates func(ctx context.Context, portal *bridgev2.Portal) bool
	var userLocal *bridgev2.UserLocalPortalInfo
	switch {
	case info.IsMpIM:
		roomType = database.RoomTypeGroupDM
		members.MemberMap = make(map[networkid.UserID]bridgev2.ChatMember, len(info.Members))
		for _, member := range info.Members {
			evtSender := s.makeEventSender(member)
			members.MemberMap[evtSender.Sender] = bridgev2.ChatMember{EventSender: evtSender}
		}
		if info.Properties == nil || !info.Properties.HasCustomMpdmName {
			info.Name, err = s.generateGroupDMName(ctx, info.Members)
			if err != nil {
				return nil, err
			}
		}
	case info.IsIM:
		roomType = database.RoomTypeDM
		selfMember := bridgev2.ChatMember{EventSender: s.makeEventSender(s.UserID)}
		otherMember := bridgev2.ChatMember{EventSender: s.makeEventSender(info.User)}
		members.OtherUserID = otherMember.Sender
		members.MemberMap = map[networkid.UserID]bridgev2.ChatMember{
			selfMember.Sender:  selfMember,
			otherMember.Sender: otherMember,
		}
		ghost, err := s.UserLogin.Bridge.GetGhostByID(ctx, slackid.MakeUserID(s.TeamID, info.User))
		if err != nil {
			return nil, err
		}
		ghost.UpdateInfoIfNecessary(ctx, s.UserLogin, bridgev2.RemoteEventUnknown)
		info.Name = ghost.Name
	case info.Name != "":
		members = s.generateMemberList(ctx, info, !s.Main.Config.ParticipantSyncOnlyOnCreate || isNew)
		if isNew && s.Main.Config.MuteChannelsByDefault {
			userLocal = &bridgev2.UserLocalPortalInfo{
				MutedUntil: &event.MutedForever,
			}
		}
	default:
		return nil, fmt.Errorf("unrecognized channel type")
	}
	if s.starredChannels.Has(info.ID) {
		if userLocal == nil {
			userLocal = &bridgev2.UserLocalPortalInfo{}
		}
		userLocal.Tag = ptr.Ptr(event.RoomTagFavourite)
	}
	if s.Main.Config.WorkspaceAvatarInRooms && (roomType == database.RoomTypeDefault || roomType == database.RoomTypeGroupDM) {
		avatar = &bridgev2.Avatar{
			ID:     s.TeamPortal.AvatarID,
			Remove: s.TeamPortal.AvatarID == "",
			MXC:    s.TeamPortal.AvatarMXC,
			Hash:   s.TeamPortal.AvatarHash,
		}
	}
	members.TotalMemberCount = info.NumMembers
	topicLevel := 0
	if info.Properties != nil {
		// Slack maps the "Posting permissions" UI to PostingRestrictedTo.Type:
		//   empty       → Everyone
		//   ["ra"]      → Everyone except guests
		//   ["admin"]   → Admins only (optionally plus specific users)
		// Topic editing follows posting permissions, so mirror that here.
		if slices.Contains(info.Properties.PostingRestrictedTo.Type, "admin") {
			topicLevel = 50
		}
	}
	var eventsDefault int
	events := map[event.Type]int{
		event.StateTopic: topicLevel,
	}
	if info.IsArchived && s.Main.br.Matrix.GetCapabilities().BatchSending {
		eventsDefault = 100
		events[event.StateTopic] = 100
		events[event.EventReaction] = 0
		events[event.EventRedaction] = 0
	}
	members.PowerLevels = &bridgev2.PowerLevelOverrides{
		EventsDefault: &eventsDefault,
		Events:        events,
	}
	members.PowerLevels.SetExtraUser(
		s.Main.br.Matrix.FormatGhostMXID(slackid.MakeUserID(s.TeamID, slackbotUserID)),
		eventsDefault,
	)
	if canAtChannel := s.canAtChannel.Load(); canAtChannel != nil && roomType != database.RoomTypeDM && s.makePortalKey(info).Receiver != "" {
		roomMentionLevel := 0
		if !*canAtChannel {
			roomMentionLevel = 100
		}
		members.PowerLevels.RoomMention = &roomMentionLevel
	}
	bumpMemberPL := func(slackUserID string, pl int) {
		userID := slackid.MakeUserID(s.TeamID, slackUserID)
		member, ok := members.MemberMap[userID]
		if !ok {
			member = bridgev2.ChatMember{EventSender: s.makeEventSender(slackUserID)}
		}
		if member.PowerLevel == nil || *member.PowerLevel < pl {
			member.PowerLevel = &pl
			members.MemberMap[userID] = member
		}
	}
	if selfPL := s.selfPowerLevel(info); selfPL > 0 {
		bumpMemberPL(s.UserID, selfPL)
	}
	topic := info.Topic.Value
	if topic == "" && roomType == database.RoomTypeDefault {
		topic = info.Purpose.Value
	}
	var name *string
	if roomType != database.RoomTypeDM || len(members.MemberMap) == 1 {
		name = ptr.Ptr(s.formatChannelName(info))
	}
	return &bridgev2.ChatInfo{
		Name:         name,
		Topic:        &topic,
		Avatar:       avatar,
		Members:      &members,
		Type:         &roomType,
		ParentID:     ptr.Ptr(slackid.MakeTeamPortalID(s.TeamID)),
		ExtraUpdates: extraUpdates,
		UserLocal:    userLocal,
		CanBackfill:  true,
	}, nil
}

func (s *SlackClient) selfPowerLevel(info *slack.Channel) int {
	if s.BootResp == nil {
		return 0
	}
	self := s.BootResp.Self
	switch {
	case self.IsPrimaryOwner, self.IsOwner:
		return 70
	case self.IsAdmin:
		return 60
	case info != nil && info.Creator == self.ID:
		return 50
	}
	return 0
}

func (s *SlackClient) displayRealNames() bool {
	switch s.BootResp.Prefs.DisplayRealNamesOverride {
	case 1:
		return true
	case -1:
		return false
	default:
		return s.BootResp.Team.Prefs.DisplayRealNames
	}
}

func (s *SlackClient) formatChannelName(info *slack.Channel) string {
	return s.Main.Config.FormatChannelName(&ChannelNameParams{
		Channel:      info,
		Team:         &s.BootResp.Team.TeamInfo,
		IsNoteToSelf: info.IsIM && info.User == s.UserID,
	})
}

func (s *SlackClient) fetchChatInfo(ctx context.Context, channelID string, isNew bool) (*bridgev2.ChatInfo, error) {
	if s.Client == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	info, err := s.fetchChatInfoWithCache(ctx, channelID, false)
	if err != nil {
		return nil, err
	} else if isNew && info.IsChannel && !info.IsMember {
		return nil, fmt.Errorf("request cancelled due to user not being in channel")
	}
	return s.wrapChatInfo(ctx, info, isNew)
}

func (s *SlackClient) resyncChatInfo(ctx context.Context, portal *bridgev2.Portal) {
	_, channelID := slackid.ParsePortalID(portal.ID)
	s.invalidateChatInfoCache(channelID)
	info, err := s.GetChatInfo(ctx, portal)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to resync chat info")
		return
	}
	portal.UpdateInfo(ctx, info, s.UserLogin, nil, time.Time{})
}

func (s *SlackClient) archivedPowerLevelOverrides(pl *event.PowerLevelsEventContent) *bridgev2.PowerLevelOverrides {
	if pl.EventsDefault != 100 {
		return nil
	}
	slackbotMXID := s.Main.br.Matrix.FormatGhostMXID(slackid.MakeUserID(s.TeamID, slackbotUserID))
	if pl.GetEventLevel(event.EventReaction) == 0 &&
		pl.GetEventLevel(event.EventRedaction) == 0 &&
		pl.GetUserLevel(slackbotMXID) >= pl.EventsDefault {
		return nil
	}
	overrides := &bridgev2.PowerLevelOverrides{
		Events: map[event.Type]int{
			event.EventReaction:  0,
			event.EventRedaction: 0,
		},
	}
	overrides.SetExtraUser(slackbotMXID, pl.EventsDefault)
	return overrides
}

func (s *SlackClient) archivedPowerLevelChange(ctx context.Context, portal *bridgev2.Portal) *bridgev2.ChatInfoChange {
	if portal == nil || portal.MXID == "" || portal.RoomType == database.RoomTypeSpace {
		return nil
	}
	member, err := s.Main.br.Matrix.GetMemberInfo(ctx, portal.MXID, s.UserLogin.UserMXID)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Stringer("room_id", portal.MXID).Msg("Failed to get user membership for archived portal check")
		return nil
	} else if member == nil || member.Membership != event.MembershipJoin {
		return nil
	}
	pl, err := s.Main.br.Matrix.GetPowerLevels(ctx, portal.MXID)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Stringer("room_id", portal.MXID).Msg("Failed to get power levels for archived portal check")
		return nil
	}
	overrides := s.archivedPowerLevelOverrides(pl)
	if overrides == nil {
		return nil
	}
	return &bridgev2.ChatInfoChange{
		MemberChanges: &bridgev2.ChatMemberList{
			OtherUserID: portal.OtherUserID,
			PowerLevels: overrides,
		},
	}
}

type archivedPowerLevelRepairEvent struct {
	simplevent.EventMeta
	client *SlackClient
}

var _ bridgev2.RemoteChatInfoChange = (*archivedPowerLevelRepairEvent)(nil)

func (evt *archivedPowerLevelRepairEvent) GetChatInfoChange(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfoChange, error) {
	return evt.client.archivedPowerLevelChange(ctx, portal), nil
}

func (s *SlackClient) repairArchivedPowerLevels(ctx context.Context, portalKey networkid.PortalKey) {
	if !s.Main.br.Matrix.GetCapabilities().BatchSending {
		return
	}
	portal, err := s.Main.br.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Object("portal_key", portalKey).Msg("Failed to get portal for archived power level check")
		return
	}
	if s.archivedPowerLevelChange(ctx, portal) == nil {
		return
	}
	s.UserLogin.QueueRemoteEvent(&archivedPowerLevelRepairEvent{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatInfoChange,
			PortalKey:    portalKey,
			OnlyExisting: true,
		},
		client: s,
	})
}

func (s *SlackClient) HandleMatrixSendError(ctx context.Context, sendErr *bridgev2.MatrixSendError) bool {
	if !errors.Is(sendErr.Err, mautrix.MForbidden) ||
		(sendErr.EventType != event.EventReaction && sendErr.EventType != event.EventRedaction) {
		return false
	}
	pl, err := s.Main.br.Matrix.GetPowerLevels(ctx, sendErr.Portal.MXID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get power levels after M_FORBIDDEN")
		return false
	}
	sender := sendErr.Intent.GetMXID()
	if pl.EventsDefault != 100 || pl.GetUserLevel(sender) >= pl.GetEventLevel(sendErr.EventType) {
		return false
	}
	sendErr.Portal.UpdateInfo(ctx, &bridgev2.ChatInfo{
		Members: &bridgev2.ChatMemberList{
			OtherUserID: sendErr.Portal.OtherUserID,
			PowerLevels: &bridgev2.PowerLevelOverrides{
				Events: map[event.Type]int{
					event.EventReaction:  0,
					event.EventRedaction: 0,
				},
			},
		},
	}, s.UserLogin, nil, time.Time{})
	pl, err = s.Main.br.Matrix.GetPowerLevels(ctx, sendErr.Portal.MXID)
	return err == nil && pl.GetUserLevel(sender) >= pl.GetEventLevel(sendErr.EventType)
}

func (s *SlackClient) getTeamInfo() *bridgev2.ChatInfo {
	name := s.Main.Config.FormatTeamName(&s.BootResp.Team.TeamInfo)
	avatarURL, _ := s.BootResp.Team.Icon["image_230"].(string)
	if s.BootResp.Team.Icon["image_default"] == true {
		avatarURL = ""
	}
	selfEvtSender := s.makeEventSender(s.UserID)
	return &bridgev2.ChatInfo{
		Name:   &name,
		Topic:  nil,
		Avatar: s.makeAvatar(avatarURL, ""),
		Members: &bridgev2.ChatMemberList{
			IsFull:           false,
			TotalMemberCount: 0,
			MemberMap:        map[networkid.UserID]bridgev2.ChatMember{selfEvtSender.Sender: {EventSender: selfEvtSender}},
			PowerLevels:      &bridgev2.PowerLevelOverrides{EventsDefault: ptr.Ptr(100)},
		},
		Type: ptr.Ptr(database.RoomTypeSpace),
		ExtraUpdates: func(ctx context.Context, portal *bridgev2.Portal) (changed bool) {
			meta := portal.Metadata.(*slackid.PortalMetadata)
			if meta.TeamDomain != s.BootResp.Team.Domain {
				meta.TeamDomain = s.BootResp.Team.Domain
				changed = true
			}
			prefs := s.BootResp.Team.Prefs
			if prefs.MsgEditWindowMins != nil && (meta.EditMaxAge == nil || *meta.EditMaxAge != *prefs.MsgEditWindowMins) {
				meta.EditMaxAge = prefs.MsgEditWindowMins
				changed = true
			}
			if prefs.AllowMessageDeletion != nil && (meta.AllowDelete == nil || *meta.AllowDelete != *prefs.AllowMessageDeletion) {
				meta.AllowDelete = prefs.AllowMessageDeletion
				changed = true
			}
			return
		},
	}
}

func (s *SlackClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	teamID, channelID := slackid.ParsePortalID(portal.ID)
	if teamID == "" {
		return nil, fmt.Errorf("invalid portal ID %q", portal.ID)
	} else if channelID == "" {
		return s.getTeamInfo(), nil
	} else {
		return s.fetchChatInfo(ctx, channelID, portal.MXID == "")
	}
}

const gravatarAvatarIDPrefix = "gravatar:"

var legacyGravatarAvatarID = regexp.MustCompile(`^(T[A-Z0-9]+-)?g[0-9a-z]+$`)

func isGravatarURL(avatarURL string) bool {
	parsed, err := url.Parse(avatarURL)
	return err == nil && (parsed.Hostname() == "gravatar.com" || strings.HasSuffix(parsed.Hostname(), ".gravatar.com"))
}

func gravatarBucket() string {
	return time.Now().UTC().Format(time.DateOnly)
}

func makeGravatarAvatarID(slackAvatarID string) string {
	return gravatarAvatarIDPrefix + slackAvatarID + ":" + gravatarBucket()
}

func gravatarRecheckDue(avatarID networkid.AvatarID) bool {
	id := string(avatarID)
	if strings.HasPrefix(id, gravatarAvatarIDPrefix) {
		return !strings.HasSuffix(id, ":"+gravatarBucket())
	}
	return legacyGravatarAvatarID.MatchString(id) || isGravatarURL(id)
}

func shouldRefetchUserInfo(ghost *bridgev2.Ghost) bool {
	return !ghost.AvatarSet || gravatarRecheckDue(ghost.AvatarID)
}

func (s *SlackClient) makeAvatar(avatarURL, slackAvatarHash string) *bridgev2.Avatar {
	avatarID := networkid.AvatarID(slackAvatarHash)
	if avatarID == "" {
		avatarID = networkid.AvatarID(avatarURL)
	}
	return &bridgev2.Avatar{
		ID: avatarID,
		Get: func(ctx context.Context) ([]byte, error) {
			return s.Main.downloadPlainFile(ctx, avatarURL, "avatar")
		},
		Remove: avatarURL == "",
	}
}

func (s *SlackClient) wrapUserInfo(userID string, info *slack.User, botInfo *slack.Bot, ghost *bridgev2.Ghost) *bridgev2.UserInfo {
	var name *string
	var avatar *bridgev2.Avatar
	var extraUpdateAvatarID networkid.AvatarID
	isBot := userID == slackbotUserID
	var ep database.ExtraProfile
	if info != nil {
		name = ptr.Ptr(s.Main.Config.FormatDisplayname(&DisplaynameParams{
			User:             info,
			Team:             &s.BootResp.Team.TeamInfo,
			DisplayRealNames: s.displayRealNames(),
		}))
		avatarURL := info.Profile.Image512
		if avatarURL == "" && (info.Enterprise.EnterpriseID != "" || strings.HasPrefix(info.ID, "W")) {
			avatarURL = info.Profile.ImageOriginal
		}
		teamID := cmp.Or(info.TeamID, s.TeamID)
		if avatarURL == "" && info.Profile.AvatarHash != "" {
			avatarURL = (&url.URL{
				Scheme: "https",
				Host:   "ca.slack-edge.com",
				Path:   fmt.Sprintf("/%s-%s-%s-512", teamID, info.ID, info.Profile.AvatarHash),
			}).String()
		}
		if avatarURL == "" {
			avatarURL = info.Profile.ImageOriginal
		}
		avatarID := info.Profile.AvatarHash
		if teamID != s.TeamID && avatarID != "" {
			avatarID = teamID + "-" + avatarID
		}
		// Slack's avatar hash for Gravatar-backed avatars doesn't change when the Gravatar image does
		isGravatar := isGravatarURL(avatarURL)
		if isGravatar {
			avatarID = makeGravatarAvatarID(cmp.Or(avatarID, avatarURL))
		}
		avatar = s.makeAvatar(avatarURL, avatarID)
		// Optimization to avoid updating legacy avatars
		oldAvatarID := string(ghost.AvatarID)
		if ghost.AvatarSet && !isGravatar && strings.HasPrefix(oldAvatarID, "https://") && (oldAvatarID == avatarURL || strings.Contains(oldAvatarID, info.Profile.AvatarHash)) {
			extraUpdateAvatarID = avatar.ID
			avatar = nil
		}
		if info.TZ != "" {
			ep.With("m.tz", info.TZ)
		}
		isBot = isBot || info.IsBot || info.IsAppUser
	} else if botInfo != nil {
		name = ptr.Ptr(s.Main.Config.FormatBotDisplayname(botInfo, &s.BootResp.Team.TeamInfo))
		avatar = s.makeAvatar(botInfo.Icons.Image72, botInfo.Icons.Image72)
		isBot = true
	}
	return &bridgev2.UserInfo{
		Identifiers:  []string{fmt.Sprintf("slack-internal:%s", userID)},
		Name:         name,
		Avatar:       avatar,
		IsBot:        &isBot,
		ExtraProfile: ep,
		ExtraUpdates: func(ctx context.Context, ghost *bridgev2.Ghost) bool {
			meta := ghost.Metadata.(*slackid.GhostMetadata)
			meta.LastSync = jsontime.UnixNow()
			if info != nil {
				meta.SlackUpdatedTS = int64(info.Updated)
			} else if botInfo != nil {
				meta.SlackUpdatedTS = int64(botInfo.Updated)
			}
			if extraUpdateAvatarID != "" {
				ghost.AvatarID = extraUpdateAvatarID
			}
			return true
		},
	}
}

func (s *SlackClient) syncManyUsers(ctx context.Context, ghosts map[string]*bridgev2.Ghost) {
	params := slack.GetCachedUsersParameters{
		CheckInteraction:        true,
		IncludeProfileOnlyUsers: true,
		UpdatedIDs:              make(map[string]int64, len(ghosts)),
	}
	for _, ghost := range ghosts {
		meta := ghost.Metadata.(*slackid.GhostMetadata)
		_, userID := slackid.ParseUserID(ghost.ID)
		params.UpdatedIDs[userID] = meta.SlackUpdatedTS
		if shouldRefetchUserInfo(ghost) {
			params.UpdatedIDs[userID] = 0
		}
	}
	zerolog.Ctx(ctx).Debug().Any("request_map", params.UpdatedIDs).Msg("Requesting user info")
	infos, err := s.Client.GetUsersCacheContext(ctx, s.TeamID, params)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get user info")
		return
	}
	zerolog.Ctx(ctx).Debug().Int("updated_user_count", len(infos)).Msg("Got user info")
	var wg sync.WaitGroup
	wg.Add(len(infos))
	for userID, info := range infos {
		ghost, ok := ghosts[userID]
		if !ok {
			wg.Done()
			zerolog.Ctx(ctx).Warn().Str("user_id", userID).Msg("Got unexpected user info")
			continue
		}
		go func() {
			defer wg.Done()
			ghost.UpdateInfo(ctx, s.wrapUserInfo(userID, info, nil, ghost))
		}()
	}
	wg.Wait()
	zerolog.Ctx(ctx).Debug().Msg("Finished syncing users")
}

func isUserNotFoundError(err error) bool {
	switch slackAPIErrorCode(err) {
	case "user_not_found", "user_not_visible":
		return true
	default:
		return false
	}
}

func (s *SlackClient) fetchUserInfo(ctx context.Context, userID string, lastUpdated int64, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	if len(userID) == 0 {
		return nil, fmt.Errorf("empty user ID")
	}
	var info *slack.User
	var botInfo *slack.Bot
	var err error
	if userID[0] == 'B' {
		botInfo, err = s.Client.GetBotInfoContext(ctx, slack.GetBotInfoParameters{
			Bot: userID,
		})
		var slackErr slack.SlackErrorResponse
		if errors.As(err, &slackErr) && slackErr.Err == "bot_not_found" {
			zerolog.Ctx(ctx).Debug().Str("bot_id", userID).Msg("Bot not found, not retrying until next sync interval")
			return &bridgev2.UserInfo{
				IsBot: ptr.Ptr(true),
				ExtraUpdates: func(ctx context.Context, ghost *bridgev2.Ghost) bool {
					ghost.Metadata.(*slackid.GhostMetadata).LastSync = jsontime.UnixNow()
					return true
				},
			}, nil
		}
	} else if s.IsRealUser {
		if shouldRefetchUserInfo(ghost) {
			lastUpdated = 0
		}
		var infos map[string]*slack.User
		infos, err = s.Client.GetUsersCacheContext(ctx, s.TeamID, slack.GetCachedUsersParameters{
			CheckInteraction:        true,
			IncludeProfileOnlyUsers: true,
			UpdatedIDs: map[string]int64{
				userID: lastUpdated,
			},
		})
		if infos != nil {
			var ok bool
			info, ok = infos[userID]
			if !ok && ghost.Name == "" {
				info, err = s.Client.GetUserInfoContext(ctx, userID)
				ok = err == nil
			}
			if !ok && (err == nil || isUserNotFoundError(err)) {
				zerolog.Ctx(ctx).Debug().Err(err).Str("user_id", userID).Msg("User not found, not retrying until next sync interval")
				return &bridgev2.UserInfo{
					ExtraUpdates: func(ctx context.Context, ghost *bridgev2.Ghost) bool {
						ghost.Metadata.(*slackid.GhostMetadata).LastSync = jsontime.UnixNow()
						return true
					},
				}, nil
			}
		}
	} else {
		info, err = s.Client.GetUserInfoContext(ctx, userID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user info for %q: %w", userID, err)
	}
	return s.wrapUserInfo(userID, info, botInfo, ghost), nil
}

const MinGhostSyncInterval = 4 * time.Hour
const MinNamelessGhostSyncInterval = 5 * time.Minute

func (s *SlackClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	return s.getUserInfo(ctx, ghost, true)
}

func (s *SlackClient) GetUserInfoForMention(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	return s.getUserInfo(ctx, ghost, false)
}

func (s *SlackClient) getUserInfo(ctx context.Context, ghost *bridgev2.Ghost, allowQueue bool) (*bridgev2.UserInfo, error) {
	if ghost.ID == "" {
		return nil, nil
	}
	meta := ghost.Metadata.(*slackid.GhostMetadata)
	_, userID := slackid.ParseUserID(ghost.ID)
	if userID == "" {
		return nil, nil
	}
	minInterval := MinGhostSyncInterval
	if ghost.Name == "" && allowQueue && userID[0] != 'B' {
		minInterval = MinNamelessGhostSyncInterval
	}
	if time.Since(meta.LastSync.Time) < minInterval {
		return nil, nil
	}
	if s.Client == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	// Don't batch-queue B-prefix bot IDs: GetUsersCacheContext is a users-only API
	// that silently ignores them, so they must go through fetchUserInfo → GetBotInfoContext.
	if allowQueue && s.IsRealUser && userID[0] != 'B' && (ghost.Name != "" || time.Since(s.initialConnect) < 1*time.Minute) {
		s.userResyncQueue <- ghost
		return nil, nil
	}
	return s.fetchUserInfo(ctx, userID, meta.SlackUpdatedTS, ghost)
}
