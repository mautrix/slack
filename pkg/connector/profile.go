// mautrix-slack - A Matrix-Slack puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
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
	"net/http"
	"os"

	"github.com/slack-go/slack"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*SlackClient)(nil)

var (
	ErrProfileAppLogin = bridgev2.RespError{
		ErrCode:    "FI.MAU.SLACK.PROFILE_APP_LOGIN",
		Err:        "Changing the profile is only supported for user logins, not app logins",
		StatusCode: http.StatusNotImplemented,
	}
	ErrProfileNameUnsupported = bridgev2.RespError(mautrix.MUnrecognized.WithMessage("Changing the Slack display name is not supported yet"))
	ErrProfileBadImage        = bridgev2.RespError{
		ErrCode:    mautrix.MInvalidParam.ErrCode,
		Err:        "Slack rejected the image. Use a square PNG, JPEG or GIF of at least 512x512 pixels.",
		StatusCode: http.StatusBadRequest,
	}
	ErrProfileNotAllowed = bridgev2.RespError{
		ErrCode:    mautrix.MForbidden.ErrCode,
		Err:        "The workspace doesn't allow changing your profile photo",
		StatusCode: http.StatusForbidden,
	}
	ErrProfileRateLimited = bridgev2.RespError{
		ErrCode:    mautrix.MLimitExceeded.ErrCode,
		Err:        "Slack is rate limiting profile changes. Please wait a moment and try again.",
		StatusCode: http.StatusBadRequest,
	}
	ErrProfileAvatarDownload = bridgev2.RespError(mautrix.MUnknown.WithMessage("Failed to download the avatar from Matrix"))
	ErrProfileUnknown        = bridgev2.RespError(mautrix.MUnknown.WithMessage("Slack failed to update the profile"))
)

// UpdateProfile changes the logged-in user's own Slack profile photo.
func (s *SlackClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	if !s.IsRealUser {
		return ErrProfileAppLogin
	}
	if params.Name != nil {
		return ErrProfileNameUnsupported
	}
	if params.Avatar == nil {
		return nil
	}
	if *params.Avatar == "" {
		return wrapSlackProfileError(s.Client.DeleteUserPhotoContext(ctx))
	}
	var uploadErr error
	err := s.Main.br.Bot.DownloadMediaToFile(ctx, *params.Avatar, nil, false, func(file *os.File) error {
		uploadErr = s.setPhotoFromFile(ctx, file.Name())
		return uploadErr
	})
	if uploadErr != nil {
		return uploadErr
	} else if err != nil {
		return fmt.Errorf("%w: %w", ErrProfileAvatarDownload, err)
	}
	return nil
}

func (s *SlackClient) setPhotoFromFile(ctx context.Context, path string) error {
	// Passing the defaults makes slackgo leave out the crop fields, so Slack uses the whole image.
	return wrapSlackProfileError(s.Client.SetUserPhotoContext(ctx, path, slack.UserSetPhotoParams{
		CropX: slack.DEFAULT_USER_PHOTO_CROP_X,
		CropY: slack.DEFAULT_USER_PHOTO_CROP_Y,
		CropW: slack.DEFAULT_USER_PHOTO_CROP_W,
	}))
}

// wrapSlackProfileError translates a Slack error from a profile call into one the client
// can show. The original error is kept in the chain for the logs.
func wrapSlackProfileError(err error) error {
	if err == nil {
		return nil
	}
	var mapped bridgev2.RespError
	switch slackAPIErrorCode(err) {
	case "bad_image", "too_large", "too_many_frames", "bad_dimensions", "invalid_form_data":
		mapped = ErrProfileBadImage
	case "not_allowed", "restricted_action", "cannot_update_admin_user", "no_permission":
		mapped = ErrProfileNotAllowed
	case "ratelimited", "rate_limited":
		mapped = ErrProfileRateLimited
	case "invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive":
		mapped = ErrLoginInvalidAuth
	case "missing_scope", "not_allowed_token_type":
		mapped = ErrProfileAppLogin
	default:
		mapped = ErrProfileUnknown
	}
	return fmt.Errorf("%w: %w", mapped, err)
}
