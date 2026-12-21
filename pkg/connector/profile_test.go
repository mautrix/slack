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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var fakeAvatarBytes = []byte("\x89PNG\r\n\x1a\nfake avatar")

type fakeProfileMatrixAPI struct {
	bridgev2.MatrixAPI
	downloadErr error
	downloaded  []id.ContentURIString
}

func (f *fakeProfileMatrixAPI) DownloadMediaToFile(_ context.Context, uri id.ContentURIString, _ *event.EncryptedFileInfo, _ bool, callback func(*os.File) error) error {
	f.downloaded = append(f.downloaded, uri)
	if f.downloadErr != nil {
		return f.downloadErr
	}
	file, err := os.CreateTemp("", "mautrix-slack-avatar-test-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err = file.Write(fakeAvatarBytes); err != nil {
		return err
	}
	return callback(file)
}

type recordedSlackCall struct {
	path   string
	form   map[string][]string
	image  []byte
	cookie string
}

type fakeSlackProfileAPI struct {
	lock     sync.Mutex
	calls    []recordedSlackCall
	response string
	status   int
}

func (f *fakeSlackProfileAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	call := recordedSlackCall{path: r.URL.Path}
	if cookie, err := r.Cookie("d"); err == nil {
		call.cookie = cookie.Value
	}
	if err := r.ParseMultipartForm(1 << 20); err == nil {
		call.form = r.MultipartForm.Value
		if files := r.MultipartForm.File["image"]; len(files) == 1 {
			fh, _ := files[0].Open()
			call.image, _ = io.ReadAll(fh)
			_ = fh.Close()
		}
	} else {
		_ = r.ParseForm()
		call.form = r.PostForm
	}
	f.lock.Lock()
	f.calls = append(f.calls, call)
	f.lock.Unlock()
	if f.status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	response := f.response
	if response == "" {
		response = `{"ok":true}`
	}
	_, _ = w.Write([]byte(response))
}

func newProfileTestClient(t *testing.T, isRealUser bool) (*SlackClient, *fakeSlackProfileAPI, *fakeProfileMatrixAPI) {
	t.Helper()
	api := &fakeSlackProfileAPI{}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	matrix := &fakeProfileMatrixAPI{}
	client := &SlackClient{
		Main:       &SlackConnector{br: &bridgev2.Bridge{Bot: matrix}},
		IsRealUser: isRealUser,
		Client: slack.New(
			"xoxc-test",
			slack.OptionAPIURL(server.URL+"/"),
			slack.OptionCookie("d", "cookie-test"),
		),
	}
	return client, api, matrix
}

func TestUpdateProfile_SetsAvatar(t *testing.T) {
	client, api, matrix := newProfileTestClient(t, true)

	err := client.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{
		Avatar: ptr.Ptr(id.ContentURIString("mxc://example.com/avatar")),
	})
	require.NoError(t, err)

	assert.Equal(t, []id.ContentURIString{"mxc://example.com/avatar"}, matrix.downloaded)
	require.Len(t, api.calls, 1)
	call := api.calls[0]
	assert.Equal(t, "/users.setPhoto", call.path)
	assert.Equal(t, fakeAvatarBytes, call.image)
	assert.Equal(t, "cookie-test", call.cookie)
	for _, field := range []string{"crop_x", "crop_y", "crop_w"} {
		assert.NotContains(t, call.form, field)
	}
}

func TestUpdateProfile_RemovesAvatar(t *testing.T) {
	client, api, matrix := newProfileTestClient(t, true)

	err := client.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{
		Avatar: ptr.Ptr(id.ContentURIString("")),
	})
	require.NoError(t, err)

	assert.Empty(t, matrix.downloaded)
	require.Len(t, api.calls, 1)
	assert.Equal(t, "/users.deletePhoto", api.calls[0].path)
}

func TestUpdateProfile_RefusesAppLogin(t *testing.T) {
	client, api, _ := newProfileTestClient(t, false)

	err := client.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{
		Avatar: ptr.Ptr(id.ContentURIString("mxc://example.com/avatar")),
	})
	assert.ErrorIs(t, err, ErrProfileAppLogin)
	assert.Empty(t, api.calls)
}

func TestUpdateProfile_RefusesName(t *testing.T) {
	client, api, _ := newProfileTestClient(t, true)

	err := client.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{
		Name:   ptr.Ptr("New name"),
		Avatar: ptr.Ptr(id.ContentURIString("mxc://example.com/avatar")),
	})
	assert.ErrorIs(t, err, ErrProfileNameUnsupported)
	assert.Empty(t, api.calls)
}

func TestUpdateProfile_NothingToDo(t *testing.T) {
	client, api, _ := newProfileTestClient(t, true)

	require.NoError(t, client.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{}))
	assert.Empty(t, api.calls)
}

func TestUpdateProfile_DownloadFailure(t *testing.T) {
	client, api, matrix := newProfileTestClient(t, true)
	matrix.downloadErr = errors.New("media not found")

	err := client.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{
		Avatar: ptr.Ptr(id.ContentURIString("mxc://example.com/missing")),
	})
	assert.ErrorIs(t, err, ErrProfileAvatarDownload)
	assert.Empty(t, api.calls)
}

func TestUpdateProfile_MapsSlackErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		status   int
		want     bridgev2.RespError
		wantHTTP int
	}{
		{"bad image", `{"ok":false,"error":"bad_image"}`, 0, ErrProfileBadImage, http.StatusBadRequest},
		{"too large", `{"ok":false,"error":"too_large"}`, 0, ErrProfileBadImage, http.StatusBadRequest},
		{"not allowed", `{"ok":false,"error":"not_allowed"}`, 0, ErrProfileNotAllowed, http.StatusForbidden},
		{"token revoked", `{"ok":false,"error":"token_revoked"}`, 0, ErrLoginInvalidAuth, http.StatusUnauthorized},
		{"rate limited", `{"ok":false,"error":"ratelimited"}`, http.StatusTooManyRequests, ErrProfileRateLimited, http.StatusBadRequest},
		{"unknown", `{"ok":false,"error":"something_new"}`, 0, ErrProfileUnknown, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, api, _ := newProfileTestClient(t, true)
			api.response = tc.response
			api.status = tc.status

			err := client.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{
				Avatar: ptr.Ptr(id.ContentURIString("mxc://example.com/avatar")),
			})
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.want)
			if tc.wantHTTP != 0 {
				var respErr bridgev2.RespError
				require.True(t, errors.As(err, &respErr))
				assert.Equal(t, tc.wantHTTP, respErr.StatusCode)
			}
		})
	}
}

func TestCapabilities_AdvertiseProfileUpdate(t *testing.T) {
	assert.True(t, (&SlackConnector{}).GetCapabilities().Provisioning.ProfileUpdate)
}
