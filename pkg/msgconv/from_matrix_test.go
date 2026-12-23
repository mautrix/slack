package msgconv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/slack-go/slack"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-slack/pkg/msgconv/matrixfmt"
	"go.mau.fi/mautrix-slack/pkg/slackid"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type testMediaBot struct {
	bridgev2.MatrixAPI
	media map[id.ContentURIString][]byte
}

func (b *testMediaBot) DownloadMediaToFile(_ context.Context, uri id.ContentURIString, _ *event.EncryptedFileInfo, _ bool, cb func(*os.File) error) error {
	f, err := os.CreateTemp("", "mautrix-slack-test-*")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err = f.Write(b.media[uri]); err != nil {
		return err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return cb(f)
}

func newMockUploadClient(t *testing.T) *slack.Client {
	n := 0
	return slack.New("xoxc-test", slack.OptionAPIURL("https://slack.test/api/"), slack.OptionHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"ok":true}`
			switch req.URL.Path {
			case "/api/files.getUploadURL":
				n++
				body = fmt.Sprintf(`{"ok":true,"file":"F%d","upload_url":"https://slack.test/up/%d"}`, n, n)
			case "/api/files.getUploadURLExternal":
				n++
				body = fmt.Sprintf(`{"ok":true,"file_id":"F%d","upload_url":"https://slack.test/up/%d"}`, n, n)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	}))
}

func TestGalleryToSlack(t *testing.T) {
	br := &bridgev2.Bridge{Bot: &testMediaBot{media: map[id.ContentURIString][]byte{"mxc://ex/1": []byte("a"), "mxc://ex/2": []byte("bb")}}}
	mc := &MessageConverter{Bridge: br, MatrixHTMLParser: matrixfmt.New2(br, nil)}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: slackid.MakePortalID("T1", "C1")}}}
	evt := &event.Event{Type: event.EventMessage}

	var unstable event.MessageEventContent
	if err := json.Unmarshal([]byte(`{"msgtype":"dm.filament.gallery","body":"Cap","itemtypes":[{"itemtype":"m.image","body":"1.jpg","url":"mxc://ex/1"},{"itemtype":"m.video","filename":"2.mp4","url":"mxc://ex/2"}]}`), &unstable); err != nil {
		t.Fatal(err)
	}
	conv, err := mc.ToSlack(context.Background(), newMockUploadClient(t), portal, &unstable, evt, nil, nil, nil, true)
	if err != nil || conv.FileShare == nil || !slices.Equal(conv.FileShare.Files, []string{"F1", "F2"}) || len(conv.FileShare.Blocks) != 1 {
		t.Fatalf("unexpected real-user gallery result: conv=%+v err=%v", conv, err)
	}

	var stable event.MessageEventContent
	if err := json.Unmarshal([]byte(`{"msgtype":"m.gallery","body":"Bot","items":[{"msgtype":"m.image","body":"1.jpg","url":"mxc://ex/1"},{"msgtype":"m.image","body":"2.jpg","url":"mxc://ex/2"}]}`), &stable); err != nil {
		t.Fatal(err)
	}
	conv, err = mc.ToSlack(context.Background(), newMockUploadClient(t), portal, &stable, evt, nil, nil, nil, false)
	if err != nil || conv.FileComplete == nil || len(conv.FileComplete.Files) != 2 || conv.FileComplete.InitialComment != "Bot" {
		t.Fatalf("unexpected bot gallery result: conv=%+v err=%v", conv, err)
	}

	if _, err = mc.ToSlack(context.Background(), newMockUploadClient(t), portal, &event.MessageEventContent{MsgType: event.MsgUnstableGallery}, evt, nil, nil, nil, true); err != ErrUnknownMsgType {
		t.Fatalf("expected ErrUnknownMsgType for empty gallery, got %v", err)
	}

	editTarget := &database.Message{ID: slackid.MakeMessageID("T1", "C1", "1700000000.000100")}
	if conv, err = mc.ToSlack(context.Background(), nil, portal, &event.MessageEventContent{MsgType: event.MsgUnstableGallery, Body: "Edited"}, evt, nil, editTarget, nil, true); err != nil || conv.SendReq == nil {
		t.Fatalf("expected gallery caption edit SendReq, got conv=%+v err=%v", conv, err)
	}
	if _, err = mc.ToSlack(context.Background(), nil, portal, &event.MessageEventContent{MsgType: event.MsgUnstableGallery}, evt, nil, editTarget, nil, true); err != ErrMediaOnlyEditCaption {
		t.Fatalf("expected ErrMediaOnlyEditCaption for empty edit, got %v", err)
	}
}
