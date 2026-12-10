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
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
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

const msgGallery event.MessageType = "m.gallery"

func isMediaMsgtype(msgType event.MessageType) bool {
	return msgType == event.MsgImage || msgType == event.MsgAudio || msgType == event.MsgVideo || msgType == event.MsgFile
}

func isGalleryMsgtype(msgType event.MessageType) bool {
	return msgType == event.MsgUnstableGallery || msgType == msgGallery
}

type ConvertedSlackMessage struct {
	SendReq      slack.MsgOption
	FileComplete *slack.CompleteUploadExternalParameters
	FileShare    *slack.ShareFileParams

	// FallbackSendReq is SendReq with the native tables rendered as code blocks. It is only
	// set when SendReq has table blocks, to retry the message if Slack rejects them.
	FallbackSendReq slack.MsgOption
}

func isTableBlock(block slack.Block) bool {
	return block.BlockType() == slack.MBTTable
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
		} else if isGalleryMsgtype(content.MsgType) {
			content.MsgType = event.MsgText
			if content.Body == "" && content.FormattedBody == "" {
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
			blocks = mc.MatrixHTMLParser.ParseBlocks(ctx, content.FormattedBody, content.Mentions, portal)
			if slices.ContainsFunc(blocks, isTableBlock) {
				// The same message with the tables as code blocks, in case Slack rejects the tables.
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
		if fallbackBlock != nil {
			converted.SendReq = slack.MsgOptionCompose(converted.SendReq, slack.MsgOptionText(content.Body, true))
			converted.FallbackSendReq = slack.MsgOptionCompose(append([]slack.MsgOption{slack.MsgOptionBlocks(fallbackBlock)}, options...)...)
		}
		return converted, nil
	case event.MsgAudio, event.MsgFile, event.MsgImage, event.MsgVideo:
		return mc.filesToSlack(ctx, client, portal, content, []*event.MessageEventContent{content}, threadRootID, isRealUser)
	case event.MsgUnstableGallery, msgGallery:
		items := content.GalleryItems
		if len(items) == 0 {
			items = content.UnstableGalleryItems
		}
		return mc.filesToSlack(ctx, client, portal, content, items, threadRootID, isRealUser)
	default:
		return nil, ErrUnknownMsgType
	}
}

func uploadFileToSlack(
	ctx context.Context,
	client *slack.Client,
	content *event.MessageEventContent,
	isRealUser bool,
	file *os.File,
) (string, string, error) {
	log := zerolog.Ctx(ctx)
	stat, err := file.Stat()
	if err != nil {
		log.Err(err).Msg("Failed to stat Matrix attachment")
		return "", "", ErrMediaDownloadFailed
	}
	filename := cmp.Or(content.GetFileName(), "file")
	var mimeType, subtype string
	if content.Info != nil {
		mimeType = content.Info.MimeType
	}
	size := stat.Size()
	if content.MSC3245Voice != nil && mimeType != "audio/webm; codecs=opus" && mimeType != "audio/mp4" && ffmpeg.Supported() {
		replFile, err := ffmpeg.ConvertPath(ctx, file.Name(), ".webm", []string{"-f", "ogg"}, []string{"-c:a", "copy"}, true)
		if err != nil {
			log.Err(err).Msg("Failed to convert voice message")
			return "", "", ErrMediaConvertFailed
		}
		// Slack web will upload a webm/opus audio file with a .m4a extension.
		// Slack servers appear to then convert it to m4a with aac.
		filename += ".m4a"
		mimeType = "audio/webm; codecs=opus"
		subtype = "slack_audio"
		file, err = os.Open(replFile)
		if err != nil {
			_ = os.Remove(replFile)
			log.Err(err).Msg("Failed to open converted voice message")
			return "", "", ErrMediaConvertFailed
		}
		defer func() {
			_ = file.Close()
			_ = os.Remove(replFile)
		}()
		info, err := file.Stat()
		if err != nil {
			log.Err(err).Msg("Failed to stat converted voice message")
			return "", "", ErrMediaConvertFailed
		}
		size = info.Size()
	} else if content.MSC3245Voice != nil && (mimeType == "audio/webm; codecs=opus" || mimeType == "audio/mp4") {
		subtype = "slack_audio"
		if !strings.HasSuffix(filename, ".m4a") {
			filename += ".m4a"
		}
	}
	if !isRealUser {
		resp, err := client.GetUploadURLExternalContext(ctx, slack.GetUploadURLExternalParameters{
			FileName: filename,
			FileSize: int(size),
		})
		if err != nil {
			log.Err(err).Msg("Failed to get file upload URL")
			return "", "", ErrMediaUploadFailed
		}
		err = client.UploadToURL(ctx, slack.UploadToURLParameters{
			UploadURL: resp.UploadURL,
			Reader:    file,
			Filename:  filename,
		})
		if err != nil {
			log.Err(err).Msg("Failed to upload file")
			return "", "", ErrMediaUploadFailed
		}
		return resp.FileID, filename, nil
	} else {
		resp, err := client.GetFileUploadURL(ctx, slack.GetFileUploadURLParameters{
			Filename: filename,
			Length:   int(size),
			SubType:  subtype,
		})
		if err != nil {
			log.Err(err).Msg("Failed to get file upload URL")
			return "", "", ErrMediaUploadFailed
		}
		err = client.UploadToURLReader(ctx, resp, mimeType, file, size)
		if err != nil {
			log.Err(err).Msg("Failed to upload file")
			return "", "", ErrMediaUploadFailed
		}
		err = client.CompleteFileUpload(ctx, resp)
		if err != nil {
			log.Err(err).Msg("Failed to complete file upload")
			return "", "", ErrMediaUploadFailed
		}
		return resp.File, filename, nil
	}
}

func (mc *MessageConverter) filesToSlack(
	ctx context.Context,
	client *slack.Client,
	portal *bridgev2.Portal,
	content *event.MessageEventContent,
	items []*event.MessageEventContent,
	threadRootID string,
	isRealUser bool,
) (*ConvertedSlackMessage, error) {
	log := zerolog.Ctx(ctx)
	var fileIDs []string
	var fileSummaries []slack.FileSummary
	for _, item := range items {
		if item == nil || (item.URL == "" && item.File == nil) {
			continue
		}
		if itemType := cmp.Or(item.MsgType, item.UnstableGalleryItemType); itemType != "" && !isMediaMsgtype(itemType) {
			continue
		}
		var uploadErr error
		err := mc.Bridge.Bot.DownloadMediaToFile(ctx, item.URL, item.File, false, func(file *os.File) error {
			var fileID, filename string
			fileID, filename, uploadErr = uploadFileToSlack(ctx, client, item, isRealUser, file)
			if uploadErr == nil {
				if isRealUser {
					fileIDs = append(fileIDs, fileID)
				} else {
					fileSummaries = append(fileSummaries, slack.FileSummary{ID: fileID, Title: filename})
				}
			}
			return uploadErr
		})
		if uploadErr != nil {
			return nil, uploadErr
		} else if err != nil {
			log.Err(err).Msg("Failed to download Matrix attachment")
			return nil, ErrMediaDownloadFailed
		}
	}
	if len(fileIDs) == 0 && len(fileSummaries) == 0 {
		return nil, ErrUnknownMsgType
	}

	var caption, captionHTML string
	if isGalleryMsgtype(content.MsgType) {
		caption = content.Body
		if content.Format == event.FormatHTML {
			captionHTML = content.FormattedBody
		}
	} else if content.FileName != "" && content.FileName != content.Body {
		caption = content.Body
		captionHTML = content.FormattedBody
	}
	_, channelID := slackid.ParsePortalID(portal.ID)
	if !isRealUser {
		return &ConvertedSlackMessage{
			FileComplete: &slack.CompleteUploadExternalParameters{
				Files:           fileSummaries,
				Channel:         channelID,
				ThreadTimestamp: threadRootID,
				InitialComment:  caption,
			},
		}, nil
	}
	var block slack.Block
	if captionHTML != "" {
		block = mc.MatrixHTMLParser.Parse(ctx, captionHTML, content.Mentions, portal)
	} else if caption != "" {
		block = slack.NewRichTextBlock("", slack.NewRichTextSection(slack.NewRichTextSectionTextElement(caption, nil)))
	}
	fileShare := &slack.ShareFileParams{
		Files:     fileIDs,
		Channel:   channelID,
		ThreadTS:  threadRootID,
		Broadcast: content.BeeperBroadcastOutsideThread,
	}
	if block != nil {
		fileShare.Blocks = []slack.Block{block}
	}
	return &ConvertedSlackMessage{FileShare: fileShare}, nil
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
