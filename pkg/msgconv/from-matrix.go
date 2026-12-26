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

package msgconv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/rs/zerolog"
	"github.com/slack-go/slack"
	"go.mau.fi/util/ffmpeg"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-slack/pkg/slackid"
)

var (
	ErrUnknownMsgType       = errors.New("unknown msgtype")
	ErrMediaDownloadFailed  = errors.New("failed to download media")
	ErrMediaUploadFailed    = errors.New("failed to reupload media")
	ErrMediaConvertFailed   = errors.New("failed to re-encode media")
	ErrMediaOnlyEditCaption = errors.New("only media message caption can be edited")
)

func isMediaMsgtype(msgType event.MessageType) bool {
	return msgType == event.MsgImage || msgType == event.MsgAudio || msgType == event.MsgVideo || msgType == event.MsgFile
}

type ConvertedSlackMessage struct {
	SendReq    slack.MsgOption
	FileUpload *slack.UploadFileParameters
	FileShare  *slack.ShareFileParams

	// FallbackSendReq is SendReq with the native tables, headings and dividers rendered as
	// text. It is only set when SendReq has any of them, to retry the message if Slack rejects
	// them.
	FallbackSendReq slack.MsgOption
}

func isTableBlock(block slack.Block) bool {
	return block.BlockType() == slack.MBTTable
}

func isHeaderOrDivider(elem slack.RichTextElement) bool {
	return elem.RichTextElementType() == slack.RTEHeader || elem.RichTextElementType() == slack.RTEDivider
}

func needsFallback(block slack.Block) bool {
	richText, ok := block.(*slack.RichTextBlock)
	return isTableBlock(block) || (ok && slices.ContainsFunc(richText.Elements, isHeaderOrDivider))
}

func (mc *MessageConverter) ToSlack(
	ctx context.Context,
	client *slack.Client,
	portal *bridgev2.Portal,
	content *event.MessageEventContent,
	evt *event.Event,
	threadRoot *database.Message,
	editTarget *database.Message,
	origSender *bridgev2.OrigSender,
	isRealUser bool,
) (conv *ConvertedSlackMessage, err error) {
	log := zerolog.Ctx(ctx)

	if evt.Type == event.EventSticker {
		// Slack doesn't have stickers, just bridge stickers as images
		content.MsgType = event.MsgImage
	}

	var editTargetID, threadRootID string
	if editTarget != nil {
		if isMediaMsgtype(content.MsgType) {
			content.MsgType = event.MsgText
			if content.FileName == "" || content.FileName == content.Body {
				return nil, ErrMediaOnlyEditCaption
			}
		}
		var ok bool
		_, _, editTargetID, ok = slackid.ParseMessageID(editTarget.ID)
		if !ok {
			return nil, fmt.Errorf("failed to parse edit target ID")
		}
	}
	if threadRoot != nil {
		threadRootMessageID := threadRoot.ID
		if threadRoot.ThreadRoot != "" {
			threadRootMessageID = threadRoot.ThreadRoot
		}
		var ok bool
		_, _, threadRootID, ok = slackid.ParseMessageID(threadRootMessageID)
		if !ok {
			return nil, fmt.Errorf("failed to parse thread root ID")
		}
	}

	switch content.MsgType {
	case event.MsgText, event.MsgEmote, event.MsgNotice:
		options := make([]slack.MsgOption, 0, 4)
		var blocks []slack.Block
		var fallbackBlock slack.Block
		if content.Format == event.FormatHTML {
			blocks = mc.MatrixHTMLParser.ParseBlocks(ctx, content.FormattedBody, content.Mentions, portal, isRealUser)
			if slices.ContainsFunc(blocks, needsFallback) {
				// The same message without native elements, in case Slack rejects them.
				fallbackBlock = mc.MatrixHTMLParser.Parse(ctx, content.FormattedBody, content.Mentions, portal)
			}
		} else {
			blocks = []slack.Block{mc.MatrixHTMLParser.ParseText(ctx, content.Body, content.Mentions, portal)}
		}
		if editTargetID != "" {
			options = append(options, slack.MsgOptionUpdate(editTargetID))
		} else if threadRootID != "" {
			options = append(options, slack.MsgOptionTS(threadRootID))
		}
		if content.MsgType == event.MsgEmote {
			options = append(options, slack.MsgOptionMeMessage())
		}
		if content.BeeperLinkPreviews != nil && len(content.BeeperLinkPreviews) == 0 {
			options = append(options, slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl())
		}
		if content.BeeperBroadcastOutsideThread {
			options = append(options, slack.MsgOptionBroadcast())
		}
		if origSender != nil {
			options = append(options, slack.MsgOptionUsername(origSender.FormattedName))
			urlProvider, ok := mc.Bridge.Matrix.(bridgev2.MatrixConnectorWithPublicMedia)
			if ok && origSender.AvatarURL != "" {
				publicAvatarURL := urlProvider.GetPublicMediaAddress(origSender.AvatarURL)
				if publicAvatarURL != "" {
					options = append(options, slack.MsgOptionIconURL(publicAvatarURL))
				}
			}
		}
		converted := &ConvertedSlackMessage{SendReq: slack.MsgOptionCompose(append([]slack.MsgOption{slack.MsgOptionBlocks(blocks...)}, options...)...)}
		if slices.ContainsFunc(blocks, isTableBlock) {
			converted.SendReq = slack.MsgOptionCompose(converted.SendReq, slack.MsgOptionText(content.Body, true))
		}
		if fallbackBlock != nil {
			converted.FallbackSendReq = slack.MsgOptionCompose(append([]slack.MsgOption{slack.MsgOptionBlocks(fallbackBlock)}, options...)...)
		}
		return converted, nil
	case event.MsgAudio, event.MsgFile, event.MsgImage, event.MsgVideo:
		var convErr error
		err = mc.Bridge.Bot.DownloadMediaToFile(ctx, content.URL, content.File, false, func(file *os.File) error {
			conv, convErr = mc.fileToSlack(ctx, client, portal, content, threadRootID, isRealUser, file)
			return convErr
		})
		if convErr != nil {
			return nil, convErr
		} else if err != nil {
			log.Err(err).Msg("Failed to download Matrix attachment")
			return nil, ErrMediaDownloadFailed
		}
		return conv, nil
	default:
		return nil, ErrUnknownMsgType
	}
}

const maxInMemoryFileSize = 100 * 1024 * 1024

func (mc *MessageConverter) fileToSlack(
	ctx context.Context,
	client *slack.Client,
	portal *bridgev2.Portal,
	content *event.MessageEventContent,
	threadRootID string,
	isRealUser bool,
	file *os.File,
) (*ConvertedSlackMessage, error) {
	log := zerolog.Ctx(ctx)
	stat, err := file.Stat()
	if err != nil {
		log.Err(err).Msg("Failed to stat Matrix attachment")
		return nil, ErrMediaDownloadFailed
	}
	var filename, caption, captionHTML, subtype string
	if content.FileName == "" || content.FileName == content.Body {
		filename = content.Body
	} else {
		filename = content.FileName
		caption = content.Body
		captionHTML = content.FormattedBody
	}
	size := stat.Size()
	if content.MSC3245Voice != nil && content.Info.MimeType != "audio/webm; codecs=opus" && content.Info.MimeType != "audio/mp4" && ffmpeg.Supported() {
		replFile, err := ffmpeg.ConvertPath(ctx, file.Name(), ".webm", []string{"-f", "ogg"}, []string{"-c:a", "copy"}, true)
		if err != nil {
			log.Err(err).Msg("Failed to convert voice message")
			return nil, ErrMediaConvertFailed
		}
		// Slack web will upload a webm/opus audio file with a .m4a extension.
		// Slack servers appear to then convert it to m4a with aac.
		filename += ".m4a"
		content.Info.MimeType = "audio/webm; codecs=opus"
		subtype = "slack_audio"
		file, err = os.Open(replFile)
		if err != nil {
			log.Err(err).Msg("Failed to open converted voice message")
			return nil, ErrMediaConvertFailed
		}
		defer func() {
			_ = file.Close()
			_ = os.Remove(replFile)
		}()
		info, err := file.Stat()
		if err != nil {
			log.Err(err).Msg("Failed to stat converted voice message")
			return nil, ErrMediaConvertFailed
		}
		size = info.Size()
	} else if content.MSC3245Voice != nil && (content.Info.MimeType == "audio/webm; codecs=opus" || content.Info.MimeType == "audio/mp4") {
		subtype = "slack_audio"
		if !strings.HasSuffix(filename, ".m4a") {
			filename += ".m4a"
		}
	}
	_, channelID := slackid.ParsePortalID(portal.ID)
	if !isRealUser {
		if size > maxInMemoryFileSize {
			return nil, bridgev2.ErrMediaTooLarge
		}
		data, err := io.ReadAll(file)
		if err != nil {
			log.Err(err).Msg("Failed to read Matrix attachment")
			return nil, ErrMediaDownloadFailed
		}
		fileUpload := &slack.UploadFileParameters{
			Filename:        filename,
			Reader:          bytes.NewReader(data),
			FileSize:        len(data),
			Channel:         channelID,
			ThreadTimestamp: threadRootID,
		}
		// TODO support broadcast outside thread flag
		if caption != "" {
			fileUpload.InitialComment = caption
		}
		return &ConvertedSlackMessage{FileUpload: fileUpload}, nil
	} else {
		resp, err := client.GetFileUploadURL(ctx, slack.GetFileUploadURLParameters{
			Filename: filename,
			Length:   int(size),
			SubType:  subtype,
		})
		if err != nil {
			log.Err(err).Msg("Failed to get file upload URL")
			return nil, ErrMediaUploadFailed
		}
		err = client.UploadToURLReader(ctx, resp, content.Info.MimeType, file, size)
		if err != nil {
			log.Err(err).Msg("Failed to upload file")
			return nil, ErrMediaUploadFailed
		}
		err = client.CompleteFileUpload(ctx, resp)
		if err != nil {
			log.Err(err).Msg("Failed to complete file upload")
			return nil, ErrMediaUploadFailed
		}
		var block slack.Block
		if captionHTML != "" {
			block = mc.MatrixHTMLParser.Parse(ctx, content.FormattedBody, content.Mentions, portal)
		} else if caption != "" {
			block = slack.NewRichTextBlock("", slack.NewRichTextSection(slack.NewRichTextSectionTextElement(caption, nil)))
		}
		fileShare := &slack.ShareFileParams{
			Files:     []string{resp.File},
			Channel:   channelID,
			ThreadTS:  threadRootID,
			Broadcast: content.BeeperBroadcastOutsideThread,
		}
		if block != nil {
			fileShare.Blocks = []slack.Block{block}
		}
		return &ConvertedSlackMessage{FileShare: fileShare}, nil
	}
}

func (mc *MessageConverter) uploadMedia(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data []byte, content *event.MessageEventContent) error {
	content.Info.Size = len(data)
	if content.Info.Width == 0 && content.Info.Height == 0 && strings.HasPrefix(content.Info.MimeType, "image/") {
		cfg, _, _ := image.DecodeConfig(bytes.NewReader(data))
		content.Info.Width, content.Info.Height = cfg.Width, cfg.Height
	}

	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, data, "", content.Info.MimeType)
	if err != nil {
		return err
	}
	if file != nil {
		content.File = file
	} else {
		content.URL = mxc
	}
	return nil
}
