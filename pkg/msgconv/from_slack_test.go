package msgconv

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/slack-go/slack"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-slack/pkg/msgconv/mrkdwn"
	"go.mau.fi/mautrix-slack/pkg/slackid"
)

type testUploadIntent struct {
	bridgev2.MatrixAPI
	n int
}

func (i *testUploadIntent) UploadMediaStream(_ context.Context, _ id.RoomID, _ int64, _ bool, cb bridgev2.FileStreamCallback) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	if _, err := cb(io.Discard); err != nil {
		return "", nil, err
	}
	i.n++
	return id.ContentURIString("mxc://ex/" + string(rune('0'+i.n))), nil, nil
}

type testDownloadClient struct {
	testUserGroupClient
	client *slack.Client
}

func (c *testDownloadClient) GetClient() *slack.Client { return c.client }

func TestSlackToMatrixGalleries(t *testing.T) {
	client := slack.New("xoxc-test", slack.OptionHTTPClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("img"))}, nil
		}),
	}))
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: slackid.MakePortalID("T1", "C1")}, MXID: "!r:ex"}}
	source := &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "T1-U1"}, Client: &testDownloadClient{client: client}}
	msg := &slack.Msg{
		Timestamp: "1700000000.000100",
		Text:      "Two *photos*",
		Files: []slack.File{
			{ID: "F1", Name: "1.jpg", Mimetype: "image/jpeg", Size: 3, OriginalW: 10, OriginalH: 10, URLPrivateDownload: "https://files.slack.com/1"},
			{ID: "F2", Name: "2.jpg", Mimetype: "image/jpeg", Size: 3, OriginalW: 10, OriginalH: 10, URLPrivateDownload: "https://files.slack.com/2"},
		},
	}

	mc := &MessageConverter{SlackMrkdwnParser: mrkdwn.New(&mrkdwn.Params{}), MaxFileSize: 1024}
	if conv := mc.ToMatrix(context.Background(), portal, &testUploadIntent{}, source, msg); len(conv.Parts) != 3 {
		t.Fatalf("expected 3 separate parts when disabled, got %d", len(conv.Parts))
	}

	mc.MSC4274Galleries = true
	conv := mc.ToMatrix(context.Background(), portal, &testUploadIntent{}, source, msg)
	if len(conv.Parts) != 1 || conv.Parts[0].Content.MsgType != event.MsgUnstableGallery || len(conv.Parts[0].Content.UnstableGalleryItems) != 2 {
		t.Fatalf("expected 1 gallery part with 2 items, got %+v", conv.Parts)
	}
	if item := conv.Parts[0].Content.UnstableGalleryItems[0]; item.UnstableGalleryItemType != event.MsgImage || item.MsgType != "" {
		t.Fatalf("unexpected gallery item: %+v", item)
	}

	single := *msg
	single.Files = msg.Files[:1]
	if conv = mc.ToMatrix(context.Background(), portal, &testUploadIntent{}, source, &single); len(conv.Parts) != 1 || conv.Parts[0].Content.MsgType != event.MsgImage {
		t.Fatalf("expected single file to stay m.image, got %+v", conv.Parts)
	}

	edited := *msg
	edited.Text = "Updated"
	edited.Edited = &slack.Edited{Timestamp: "1700000001.000100"}
	existing := []*database.Message{{ID: slackid.MakeMessageID("T1", "C1", msg.Timestamp), MXID: "$orig", Metadata: &slackid.MessageMetadata{IsGallery: true, CaptionMerged: true}}}
	edit, err := mc.EditToMatrix(context.Background(), portal, &testUploadIntent{}, source, &edited, msg, existing)
	if err != nil || len(edit.ModifiedParts) != 1 || edit.ModifiedParts[0].Content.MsgType != event.MsgUnstableGallery || edit.ModifiedParts[0].Content.Body != "Updated" {
		t.Fatalf("unexpected gallery edit: edit=%+v err=%v", edit, err)
	}
}
