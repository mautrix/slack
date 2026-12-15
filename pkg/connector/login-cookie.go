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
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"

	"go.mau.fi/mautrix-slack/pkg/slackid"
)

const LoginFlowIDAuthToken = "token"
const LoginStepIDAuthToken = "fi.mau.slack.login.enter_auth_token"
const LoginStepIDComplete = "fi.mau.slack.login.complete"

func (s *SlackConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{{
		Name:        msgFlowEmailName.Message(),
		Description: msgFlowEmailDescription.Message(),
		ID:          LoginFlowIDEmail,
	}, {
		Name:        msgFlowTokenName.Message(),
		Description: msgFlowTokenDescription.Message(),
		ID:          LoginFlowIDAuthToken,
	}, {
		Name:        msgFlowAppName.Message(),
		Description: msgFlowAppDescription.Message(),
		ID:          LoginFlowIDApp,
	}}
}

func (s *SlackConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	switch flowID {
	case LoginFlowIDEmail:
		return &SlackEmailLogin{
			User: user,
			API:  newSlackLoginAPI(),
		}, nil
	case LoginFlowIDAuthToken:
		return &SlackTokenLogin{
			User: user,
		}, nil
	case LoginFlowIDApp:
		return &SlackAppLogin{
			User: user,
		}, nil
	default:
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
}

type SlackTokenLogin struct {
	User *bridgev2.User
}

var _ bridgev2.LoginProcessCookies = (*SlackTokenLogin)(nil)

const ExtractSlackTokenJS = `
(window.mautrixSlackTokenPromise ??= new Promise(resolve => {
	const style = document.createElement("style")
	style.textContent = ".c-google_login, .c-apple_login, .c-horizontal_content_rule { display: none !important; }"
	document.documentElement.append(style)
	// Don't open workspaces in a new window
	document.addEventListener("click", evt => {
		const link = evt.target.closest?.(".p-workspaces_list__link")
		if (link) {
			link.target = ""
		}
	}, true)
	let mautrixSlackTokenCheckInterval
	let useSlackInBrowserClicked = false
	function mautrixFindSlackToken() {
		// Automatically click the "Use Slack in Browser" button
		if (/\.slack\.com$/.test(window.location.host)) {
			const link = document.querySelector('[data-qa="ssb_redirect_open_in_browser"]')
			if (link && !useSlackInBrowserClicked) {
				location.href = link.getAttribute("href")
				useSlackInBrowserClicked = true
			}
		}
		if (!localStorage.localConfig_v2?.includes("xoxc-")) {
			return
		}
		const auth_token = Object.values(JSON.parse(localStorage.localConfig_v2).teams)[0].token
		window.clearInterval(mautrixSlackTokenCheckInterval)
		resolve({ auth_token })
	}
	mautrixSlackTokenCheckInterval = window.setInterval(mautrixFindSlackToken, 1000)
}))
`

func slackTokenCookiesParams(url string) *bridgev2.LoginCookiesParams {
	return &bridgev2.LoginCookiesParams{
		URL:            url,
		UserAgent:      "",
		UserAgentHints: []bridgev2.UserAgentHint{bridgev2.UserAgentHintDesktop},
		Fields: []bridgev2.LoginCookieField{{
			ID:       "auth_token",
			Required: true,
			Sources: []bridgev2.LoginCookieFieldSource{{
				Type: bridgev2.LoginCookieTypeSpecial,
				Name: "fi.mau.slack.auth_token",
			}, {
				Type:            bridgev2.LoginCookieTypeRequestBody,
				Name:            "token",
				RequestURLRegex: `^https://.+?\.slack\.com/api/(client|experiments|api|users|teams|conversations)\..+$`,
			}},
			Pattern: `^xoxc-.+$`,
		}, {
			ID:       "cookie_token",
			Required: true,
			Sources: []bridgev2.LoginCookieFieldSource{{
				Type:         bridgev2.LoginCookieTypeCookie,
				Name:         "d",
				CookieDomain: "slack.com",
			}},
			Pattern: `^xoxd-[a-zA-Z0-9/+=%]+$`,
		}},
		ExtractJS: ExtractSlackTokenJS,
	}
}

func (s *SlackTokenLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return &bridgev2.LoginStep{
		Type:          bridgev2.LoginStepTypeCookies,
		StepID:        LoginStepIDAuthToken,
		Instructions:  msgStepAuthTokenInstructions.Message(),
		CookiesParams: slackTokenCookiesParams("https://slack.com/signin"),
	}, nil
}

func (s *SlackTokenLogin) Cancel() {}

func (s *SlackTokenLogin) SubmitCookies(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	token, cookieToken := input["auth_token"], input["cookie_token"]
	if unescaped, err := url.PathUnescape(cookieToken); err == nil {
		cookieToken = unescaped
	}
	client := makeSlackClient(&s.User.Log, token, cookieToken, "")
	if err := client.FetchVersionData(ctx); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch version data")
	}
	info, err := client.ClientUserBootContext(ctx, time.Time{})
	if err != nil {
		return nil, wrapSlackLoginError(err)
	}
	ul, err := s.User.NewLogin(ctx, &database.UserLogin{
		ID:         slackid.MakeUserLoginID(info.Team.ID, info.Self.ID),
		RemoteName: fmt.Sprintf("%s - %s", info.Team.Name, info.Self.Profile.Email),
		Metadata: &slackid.UserLoginMetadata{
			Email:       info.Self.Profile.Email,
			Token:       token,
			CookieToken: cookieToken,
		},
	}, &bridgev2.NewLoginParams{
		DeleteOnConflict:  true,
		DontReuseExisting: false,
	})
	if err != nil {
		return nil, err
	}
	sc := ul.Client.(*SlackClient)
	err = sc.connect(ul.Log.WithContext(context.Background()), nil, info)
	if err != nil {
		return nil, wrapSlackLoginError(fmt.Errorf("failed to connect after login: %w", err))
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: msgStepCompleteInstructions.Render(l10n.Params{"workspace": info.Team.Name, "user": info.Self.Profile.Email}),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}
