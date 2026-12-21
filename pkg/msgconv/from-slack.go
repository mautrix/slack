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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"image"
	"io"
	"mime"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gabriel-vasile/mimetype"
	"github.com/rs/zerolog"
	"github.com/slack-go/slack"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/exmime"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"

	"go.mau.fi/mautrix-slack/pkg/slackid"
)

func (mc *MessageConverter) ToMatrix(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	source *bridgev2.UserLogin,
	msg *slack.Msg,
) *bridgev2.ConvertedMessage {
	ctx = context.WithValue(ctx, contextKeyPortal, portal)
	ctx = context.WithValue(ctx, contextKeySource, source)
	client := source.Client.(SlackClientProvider).GetClient()
	output := &bridgev2.ConvertedMessage{}
	if msg.ThreadTimestamp != "" && msg.ThreadTimestamp != msg.Timestamp {
		teamID, channelID := slackid.ParsePortalID(portal.ID)
		output.ThreadRoot = ptr.Ptr(slackid.MakeMessageID(teamID, channelID, msg.ThreadTimestamp))
	}
	pollPart := mc.makePollPart(ctx, portal, msg, msg.BotID, msg.IsEphemeral)
	textPart := mc.makeTextPart(ctx, msg, portal, intent, client, msg.IsEphemeral, pollPart != nil)
	if textPart != nil {
		output.Parts = append(output.Parts, textPart)
	}
	for i, file := range msg.Files {
		// mode=tombstone seems to mean the file was deleted
		if file.Mode == "tombstone" || isCanvas(&file) {
			continue
		}
		partID := slackid.MakePartID(slackid.PartTypeFile, i, file.ID)
		output.Parts = append(output.Parts, mc.slackFileToMatrix(ctx, portal, intent, client, partID, &file))
	}
	for i, att := range msg.Attachments {
		if !isImageAttachment(&att) {
			continue
		}
		part, err := mc.renderImageBlock(ctx, portal, intent, att.Blocks.BlockSet[0].(*slack.ImageBlock).ImageURL)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to render image block")
		} else {
			part.ID = slackid.MakePartID(slackid.PartTypeAttachment, len(msg.Files)+i, att.IDString())
			output.Parts = append(output.Parts, part)
		}
	}
	imageBlockParts := mc.imageBlocksToMatrix(ctx, portal, intent, msg.Blocks, nil)
	if len(output.Parts) == 0 && len(imageBlockParts) == 0 {
		output.Parts = append(output.Parts, &bridgev2.ConvertedMessagePart{
			Type:       event.EventMessage,
			Content:    &event.MessageEventContent{MsgType: event.MsgText},
			DontBridge: true,
		})
	} else if output.MergeCaption() {
		output.Parts[0].DBMetadata = &slackid.MessageMetadata{
			CaptionMerged: true,
		}
	}
	output.Parts = append(output.Parts, imageBlockParts...)
	if pollPart != nil {
		output.Parts = append(output.Parts, pollPart)
	}
	if msg.SubType == slack.MsgSubTypeThreadBroadcast {
		for _, part := range output.Parts {
			part.Content.BeeperBroadcastOutsideThread = true
		}
	}
	if msg.Username != "" {
		for _, part := range output.Parts {
			// TODO reupload avatar
			part.Content.BeeperPerMessageProfile = &event.BeeperPerMessageProfile{
				ID:          msg.Username,
				Displayname: msg.Username,
			}
		}
	}
	return output
}

func (mc *MessageConverter) EditToMatrix(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	source *bridgev2.UserLogin,
	msg *slack.Msg,
	origMsg *slack.Msg,
	existing []*database.Message,
	eventTS time.Time,
) (*bridgev2.ConvertedEdit, error) {
	editTargetPart := existing[0]
	if textPartIdx := slices.IndexFunc(existing, func(part *database.Message) bool { return part.PartID == "" }); textPartIdx >= 0 {
		editTargetPart = existing[textPartIdx]
	}
	meta := editTargetPart.Metadata.(*slackid.MessageMetadata)
	if msg.Edited != nil && meta.LastEditTS >= msg.Edited.Timestamp {
		return nil, fmt.Errorf(
			"%w: last bridged edit is same as or newer than this one (%s >= %s)",
			bridgev2.ErrIgnoringRemoteEvent, meta.LastEditTS, msg.Edited.Timestamp,
		)
	}
	ctx = context.WithValue(ctx, contextKeyPortal, portal)
	ctx = context.WithValue(ctx, contextKeySource, source)
	client := source.Client.(SlackClientProvider).GetClient()
	output := &bridgev2.ConvertedEdit{}
	existingMap := make(map[networkid.PartID]*database.Message, len(existing))
	blockPartIDs := imageBlockPartIDs(msg.Blocks)
	for _, part := range existing {
		existingMap[part.PartID] = part
		partType, _, innerPartID, ok := slackid.ParsePartID(part.PartID)
		if ok && partType == slackid.PartTypeBlock {
			if !slices.Contains(blockPartIDs, part.PartID) {
				output.DeletedParts = append(output.DeletedParts, part)
			}
		} else if ok && partType == slackid.PartTypeAttachment {
			attachmentStillExists := slices.ContainsFunc(msg.Attachments, func(attachment slack.Attachment) bool {
				return attachment.IDString() == innerPartID
			})
			if !attachmentStillExists {
				output.DeletedParts = append(output.DeletedParts, part)
			}
		}
	}
	existingPoll, hasExistingPoll := existingMap[PollPartID]
	var existingPollMeta *slackid.PollMetadata
	if hasExistingPoll {
		existingPollMeta = existingPoll.Metadata.(*slackid.MessageMetadata).Poll
	}
	isEphemeral := msg.IsEphemeral || (origMsg != nil && origMsg.IsEphemeral) || (existingPollMeta != nil && existingPollMeta.IsEphemeral)
	botID := msg.BotID
	if botID == "" && existingPollMeta != nil {
		botID = existingPollMeta.BotID
	}
	pollPart := mc.makePollPart(ctx, portal, msg, botID, isEphemeral)
	modifiedPart := mc.makeTextPart(ctx, msg, portal, intent, client, isEphemeral, pollPart != nil)
	var addedParts []*bridgev2.ConvertedMessagePart
	captionMerged := false
	for i, file := range msg.Files {
		if isCanvas(&file) {
			continue
		}
		partID := slackid.MakePartID(slackid.PartTypeFile, i, file.ID)
		existingPart, ok := existingMap[partID]
		if file.Mode == "tombstone" {
			if ok {
				output.DeletedParts = append(output.DeletedParts, existingPart)
			}
		} else {
			// For edits where there's either only one media part, or there was no text part,
			// we'll need to fetch the first media part to merge it in
			if !captionMerged && modifiedPart != nil && (len(msg.Files) == 1 || editTargetPart.PartID != "") {
				if editTargetPart.PartID != "" {
					if !ok {
						continue
					}
					editTargetPart = existingPart
				}
				filePart := mc.slackFileToMatrix(ctx, portal, intent, client, partID, &file)
				modifiedPart = bridgev2.MergeCaption(modifiedPart, filePart)
				modifiedPart.DBMetadata = &slackid.MessageMetadata{
					CaptionMerged: true,
				}
				captionMerged = true
			}
		}
	}
	// TODO this doesn't handle edits to captions in msg.Attachments gifs properly
	if modifiedPart != nil {
		if msg.Username != "" {
			modifiedPart.Content.BeeperPerMessageProfile = &event.BeeperPerMessageProfile{
				ID:          msg.Username,
				Displayname: msg.Username,
			}
		}
		if msg.SubType == slack.MsgSubTypeThreadBroadcast {
			modifiedPart.Content.BeeperBroadcastOutsideThread = true
		}
		if editTargetPart.HasFakeMXID() && editTargetPart.ThreadRoot != "" {
			threadRoot, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, editTargetPart.ThreadRoot)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get thread root for first content of empty message")
			} else if threadRoot != nil && !threadRoot.HasFakeMXID() {
				modifiedPart.Content.GetRelatesTo().SetThread(threadRoot.MXID, threadRoot.MXID)
			}
		}
		if editTargetPart.PartID != "" && !captionMerged {
			if msg.Edited != nil {
				modifiedPart.DBMetadata = &slackid.MessageMetadata{LastEditTS: msg.Edited.Timestamp}
			}
			addedParts = append(addedParts, modifiedPart)
		} else {
			editPart := modifiedPart.ToEditPart(editTargetPart)
			if msg.Edited != nil {
				meta.LastEditTS = msg.Edited.Timestamp
			} else {
				if editPart.TopLevelExtra == nil {
					editPart.TopLevelExtra = make(map[string]any)
				}
				editPart.TopLevelExtra["com.beeper.dont_render_edited"] = true
			}
			output.ModifiedParts = append(output.ModifiedParts, editPart)
		}
	} else if editTargetPart.PartID == "" && !meta.CaptionMerged && !editTargetPart.HasFakeMXID() {
		output.DeletedParts = append(output.DeletedParts, editTargetPart)
	}
	for _, part := range mc.imageBlocksToMatrix(ctx, portal, intent, msg.Blocks, existingMap) {
		if msg.Username != "" {
			part.Content.BeeperPerMessageProfile = &event.BeeperPerMessageProfile{
				ID:          msg.Username,
				Displayname: msg.Username,
			}
		}
		if msg.SubType == slack.MsgSubTypeThreadBroadcast {
			part.Content.BeeperBroadcastOutsideThread = true
		}
		addedParts = append(addedParts, part)
	}
	hasPollVotes := slices.ContainsFunc(existing, func(part *database.Message) bool {
		return strings.HasPrefix(string(part.PartID), PollVotePartPrefix)
	})
	samePoll := hasExistingPoll && pollPart != nil && !hasPollVotes && existingPollMeta != nil &&
		existingPollMeta.Question == pollPart.DBMetadata.(*slackid.MessageMetadata).Poll.Question &&
		slices.EqualFunc(
			existingPollMeta.Actions,
			pollPart.DBMetadata.(*slackid.MessageMetadata).Poll.Actions,
			func(a, b *slackid.PollAction) bool { return a != nil && b != nil && *a == *b },
		)
	if !samePoll {
		if hasExistingPoll {
			for _, part := range existing {
				if !strings.HasPrefix(string(part.PartID), PollVotePartPrefix) {
					continue
				}
				if err := portal.Bridge.DB.Message.Delete(ctx, part.RowID); err != nil {
					zerolog.Ctx(ctx).Err(err).Str("part_id", string(part.PartID)).Msg("Failed to delete poll vote")
				}
			}
			removed, err := mc.removePollPart(ctx, portal, intent, existingPoll, eventTS, pollPart != nil)
			if err != nil {
				return nil, err
			}
			if !removed {
				output.DeletedParts = append(output.DeletedParts, existingPoll)
			}
		}
		if pollPart != nil {
			if msg.Username != "" {
				pollPart.Content.BeeperPerMessageProfile = &event.BeeperPerMessageProfile{
					ID:          msg.Username,
					Displayname: msg.Username,
				}
			}
			pollPart.Content.BeeperBroadcastOutsideThread = msg.SubType == slack.MsgSubTypeThreadBroadcast
			addedParts = append(addedParts, pollPart)
		}
	}
	if len(addedParts) > 0 {
		output.AddedParts = &bridgev2.ConvertedMessage{Parts: addedParts}
		if msg.ThreadTimestamp != "" && msg.ThreadTimestamp != msg.Timestamp {
			teamID, channelID := slackid.ParsePortalID(portal.ID)
			output.AddedParts.ThreadRoot = ptr.Ptr(slackid.MakeMessageID(teamID, channelID, msg.ThreadTimestamp))
		}
	}
	return output, nil
}

func (mc *MessageConverter) removePollPart(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, part *database.Message, ts time.Time, replacing bool) (bool, error) {
	log := zerolog.Ctx(ctx).With().Stringer("poll_mxid", part.MXID).Logger()
	if !part.HasFakeMXID() {
		_, err := intent.SendMessage(ctx, portal.MXID, event.EventRedaction, &event.Content{
			Parsed: &event.RedactionEventContent{
				Redacts:               part.MXID,
				DontRenderPlaceholder: true,
			},
		}, &bridgev2.MatrixSendExtra{
			Timestamp:   ts,
			MessageMeta: part,
		})
		if err != nil {
			log.Err(err).Msg("Failed to redact poll part of answered prompt")
			return false, nil
		}
	}
	if err := portal.Bridge.DB.Message.Delete(ctx, part.RowID); err != nil {
		log.Err(err).Msg("Failed to delete poll part of answered prompt from database")
		if replacing {
			return false, fmt.Errorf("failed to delete poll part from database: %w", err)
		}
	}
	return true, nil
}

func imageBlockPartIDs(blocks slack.Blocks) []networkid.PartID {
	if isGiphyBlocks(blocks) {
		return nil
	}
	partIDs := make([]networkid.PartID, len(blocks.BlockSet))
	urlCounts := make(map[string]int)
	for i, block := range blocks.BlockSet {
		if !isImageBlockWithURL(block) {
			continue
		}
		imageURL := block.(*slack.ImageBlock).ImageURL
		urlHash := sha256.Sum256([]byte(imageURL))
		partIDs[i] = slackid.MakePartID(slackid.PartTypeBlock, urlCounts[imageURL], hex.EncodeToString(urlHash[:8]))
		urlCounts[imageURL]++
	}
	return partIDs
}

func (mc *MessageConverter) imageBlocksToMatrix(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	blocks slack.Blocks,
	existing map[networkid.PartID]*database.Message,
) []*bridgev2.ConvertedMessagePart {
	var parts []*bridgev2.ConvertedMessagePart
	for i, partID := range imageBlockPartIDs(blocks) {
		if partID == "" || existing[partID] != nil {
			continue
		}
		imageBlock := blocks.BlockSet[i].(*slack.ImageBlock)
		part, err := mc.renderImageBlock(ctx, portal, intent, imageBlock.ImageURL)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to render image block")
			part = makeErrorMessage(partID, "Failed to bridge image")
		} else {
			part.ID = partID
			if imageBlock.Title != nil && imageBlock.Title.Text != "" {
				part.Content.FileName = part.Content.Body
				part.Content.Body = imageBlock.Title.Text
			}
		}
		parts = append(parts, part)
	}
	return parts
}

func (mc *MessageConverter) makeTextPart(ctx context.Context, msg *slack.Msg, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, client *slack.Client, isEphemeral, hasPoll bool) *bridgev2.ConvertedMessagePart {
	var text string
	if msg.Text != "" {
		text = msg.Text
	}
	for _, attachment := range msg.Attachments {
		if text != "" {
			text += "\n"
		}
		if attachment.Text != "" {
			text += attachment.Text
		} else if attachment.Fallback != "" {
			text += attachment.Fallback
		}
	}
	var textPart *bridgev2.ConvertedMessagePart
	ctx = context.WithValue(ctx, contextKeyMessageFiles, msg.Files)
	ctx = context.WithValue(ctx, contextKeyHasPoll, hasPoll)
	if len(msg.Blocks.BlockSet) != 0 || len(msg.Attachments) != 0 {
		textPart = mc.trySlackBlocksToMatrix(ctx, portal, intent, msg.Blocks, msg.Attachments)
	} else if text != "" {
		textPart = mc.slackTextToMatrix(ctx, text)
	}
	if textPart != nil {
		switch msg.SubType {
		case slack.MsgSubTypeMeMessage:
			textPart.Content.MsgType = event.MsgEmote
		case slack.MsgSubTypeAssistantAppThread:
			textPart.Content.MsgType = event.MsgNotice
		case "huddle_thread":
			textPart.Content.MsgType = event.MsgNotice
			if msg.Room == nil || !msg.Room.HasEnded {
				teamID, channelID := slackid.ParsePortalID(portal.ID)
				textPart.Content.EnsureHasHTML()
				textPart.Content.Body += fmt.Sprintf("\n\nJoin via the Slack app: https://app.slack.com/client/%s/%s", teamID, channelID)
				textPart.Content.FormattedBody += fmt.Sprintf(`<p><a href="https://app.slack.com/client/%s/%s">Click here to join via the Slack app</a></p>`, teamID, channelID)
			}
		}
		if isEphemeral && textPart.Content.MsgType == event.MsgText {
			textPart.Content.MsgType = event.MsgNotice
		}
	}
	renderedCanvases := make(exmaps.Set[string])
	for _, block := range msg.Blocks.BlockSet {
		if richText, ok := block.(*slack.RichTextBlock); ok {
			collectCanvasElementIDs(richText.Elements, renderedCanvases)
		}
	}
	for _, file := range msg.Files {
		if renderedCanvases.Has(file.ID) || file.Mode == "tombstone" || !isCanvas(&file) {
			continue
		}
		canvasHTML := fmt.Sprintf("<p>%s</p>", mc.renderCanvasLink(ctx, client, &file))
		if textPart == nil {
			content := format.HTMLToContent(canvasHTML)
			content.Mentions = &event.Mentions{}
			textPart = &bridgev2.ConvertedMessagePart{
				Type:    event.EventMessage,
				Content: &content,
			}
		} else {
			canvasContent := format.HTMLToContent(canvasHTML)
			textPart.Content.EnsureHasHTML()
			textPart.Content.Body += "\n\n" + canvasContent.Body
			textPart.Content.FormattedBody += canvasHTML
		}
	}
	return textPart
}

func collectCanvasElementIDs(elements []slack.RichTextElement, into exmaps.Set[string]) {
	for _, element := range elements {
		var sectionElements []slack.RichTextSectionElement
		switch typedElement := element.(type) {
		case *slack.RichTextSection:
			sectionElements = typedElement.Elements
		case *slack.RichTextQuote:
			sectionElements = typedElement.Elements
		case *slack.RichTextPreformatted:
			sectionElements = typedElement.Elements
		case *slack.RichTextList:
			collectCanvasElementIDs(typedElement.Elements, into)
		}
		for _, sectionElement := range sectionElements {
			if canvas, ok := sectionElement.(*slack.RichTextSectionCanvasElement); ok {
				into.Add(canvas.FileID)
			}
		}
	}
}

func isCanvas(file *slack.File) bool {
	return file.Filetype == "quip"
}

func (mc *MessageConverter) renderCanvasLink(ctx context.Context, client *slack.Client, file *slack.File) string {
	title, permalink := file.Title, file.Permalink
	if title == "" || permalink == "" {
		info, _, _, err := client.GetFileInfoContext(ctx, file.ID, 0, 0)
		if err != nil || info == nil {
			zerolog.Ctx(ctx).Err(err).Str("file_id", file.ID).Msg("Failed to fetch canvas info")
		} else {
			title = cmp.Or(title, info.Title)
			permalink = cmp.Or(permalink, info.Permalink)
		}
	}
	titleHTML := mc.mrkdwnToMatrixHtml(ctx, html.UnescapeString(cmp.Or(title, file.PrettyType, "Canvas")), &event.Mentions{})
	if permalink == "" {
		return fmt.Sprintf("<b>%s</b>", titleHTML)
	}
	return fmt.Sprintf(`<b>%s</b><br><a href="%s">Open the canvas in Slack</a>`, titleHTML, html.EscapeString(permalink))
}

func (mc *MessageConverter) slackTextToMatrix(ctx context.Context, text string) *bridgev2.ConvertedMessagePart {
	mentions := &event.Mentions{}
	content := format.HTMLToContent(mc.mrkdwnToMatrixHtml(ctx, text, mentions))
	content.Mentions = mentions
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: &content,
	}
}

func makeErrorMessage(partID networkid.PartID, message string, args ...any) *bridgev2.ConvertedMessagePart {
	if len(args) > 0 {
		message = fmt.Sprintf(message, args...)
	}
	return &bridgev2.ConvertedMessagePart{
		ID:   partID,
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    message,
		},
	}
}

var ErrHTMLFile = errors.New("received HTML file")

func isHTMLFileResponse(resp *http.Response) bool {
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "text/html" {
		return false
	}
	disp, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	return disp != "attachment"
}

func OpenSlackFile(ctx context.Context, client *slack.Client, url string) (*http.Response, error) {
	resp, err := client.GetFileResponseContext(ctx, url)
	if err != nil {
		return nil, err
	}
	if isHTMLFileResponse(resp) {
		_ = resp.Body.Close()
		return nil, ErrHTMLFile
	}
	return resp, nil
}

func downloadSlackFile(ctx context.Context, client *slack.Client, url string, dest io.Writer) error {
	resp, err := OpenSlackFile(ctx, client, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(dest, resp.Body)
	return err
}

func (mc *MessageConverter) slackFileToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, client *slack.Client, partID networkid.PartID, file *slack.File) *bridgev2.ConvertedMessagePart {
	log := zerolog.Ctx(ctx).With().Str("file_id", file.ID).Logger()
	if file.FileAccess == "check_file_info" {
		connectFile, _, _, err := client.GetFileInfoContext(ctx, file.ID, 0, 0)
		if err != nil || connectFile == nil {
			log.Err(err).Str("file_id", file.ID).Msg("Failed to fetch slack connect file info")
			return makeErrorMessage(partID, "Failed to fetch Slack Connect file")
		}
		file = connectFile
	}
	if file.Size > mc.MaxFileSize {
		log.Debug().Int("file_size", file.Size).Msg("Dropping too large file")
		return makeErrorMessage(partID, "Too large file (%d MB)", file.Size/1_000_000)
	}
	content := convertSlackFileMetadata(file)
	var url string
	if file.URLPrivateDownload != "" {
		url = file.URLPrivateDownload
	} else if file.URLPrivate != "" {
		url = file.URLPrivate
	}
	if url == "" && file.PermalinkPublic == "" {
		log.Warn().Msg("No usable URL found in file object")
		return makeErrorMessage(partID, "File URL not found")
	} else if file.IsExternal {
		return makeErrorMessage(partID, "Unsupported external file")
	}
	convertAudio := file.SubType == "slack_audio" && ffmpeg.Supported()
	needsMediaSize := content.Info.Width == 0 && content.Info.Height == 0 && strings.HasPrefix(content.Info.MimeType, "image/")
	requireFile := convertAudio || needsMediaSize || content.Info.MimeType == ""
	if mc.DirectMedia && !requireFile {
		if part := mc.directMediaFilePart(ctx, partID, file.ID, &content); part != nil {
			return part
		}
	}
	var retErr *bridgev2.ConvertedMessagePart
	reuploadFunc := func(dest io.Writer) (res *bridgev2.FileStreamResult, err error) {
		res = &bridgev2.FileStreamResult{
			ReplacementFile: "",
			FileName:        file.Name,
			MimeType:        content.Info.MimeType,
		}
		if url != "" {
			err = downloadSlackFile(ctx, client, url, dest)
			if errors.Is(err, ErrHTMLFile) {
				log.Warn().Msg("Received HTML file from Slack, retrying in 5 seconds")
				select {
				case <-time.After(5 * time.Second):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				err = downloadSlackFile(ctx, client, url, dest)
			}
		} else if file.PermalinkPublic != "" {
			var req *http.Request
			var resp *http.Response
			req, err = http.NewRequestWithContext(ctx, http.MethodGet, file.PermalinkPublic, nil)
			if err == nil {
				// Large files are streamed, so only the context bounds the whole download.
				client := mc.HTTP
				client.Timeout = 0
				resp, err = client.Do(req)
			}
			if err == nil {
				_, err = io.Copy(dest, resp.Body)
				_ = resp.Body.Close()
			}
		}
		if err != nil {
			log.Err(err).Msg("Failed to download file from Slack")
			retErr = makeErrorMessage(partID, "Failed to download file from Slack")
			return
		}
		if content.Info.MimeType == "" {
			destFile := dest.(*os.File)
			_, err = destFile.Seek(0, io.SeekStart)
			if err != nil {
				log.Err(err).Msg("Failed to seek to start of temp file to detect mimetype")
			} else if mim, err := mimetype.DetectReader(destFile); err != nil {
				log.Err(err).Msg("Failed to detect mimetype")
			} else {
				content.Info.MimeType = mim.String()
				res.MimeType = mim.String()
				content.MsgType = mimeToMsgType(mim.String())
			}
		}
		if convertAudio {
			sourceMime := file.Mimetype
			// Slack claims audio messages are webm/opus, but actually stores mp4/aac?
			if strings.HasSuffix(url, ".mp4") || strings.HasSuffix(url, ".m4a") {
				sourceMime = "audio/mp4"
			}
			demuxer := ffmpeg.DemuxerFromMime(sourceMime)
			if demuxer == "" {
				log.Debug().Str("source_mime", sourceMime).Msg("No demuxer found for mime type")
				retErr = makeErrorMessage(partID, "Failed to convert voice message: unsupported mime type")
				return nil, fmt.Errorf("no demuxer found for mimetype %s", sourceMime)
			}
			destFile := dest.(*os.File)
			res.ReplacementFile, err = ffmpeg.ConvertPath(ctx, destFile.Name(), ".ogg", []string{"-f", demuxer}, []string{"-c:a", "libopus"}, true)
			if err != nil {
				log.Err(err).Msg("Failed to convert voice message")
				retErr = makeErrorMessage(partID, "Failed to convert voice message")
				return
			}
			var info os.FileInfo
			info, err = os.Stat(res.ReplacementFile)
			if err != nil {
				log.Err(err).Msg("Failed to get info of converted voice message")
				retErr = makeErrorMessage(partID, "Failed to convert voice message")
				return
			}
			content.Info.Size = int(info.Size())
			content.Info.MimeType = "audio/ogg"
			content.Body += ".ogg"
			content.MsgType = event.MsgAudio
			res.MimeType = "audio/ogg"
			res.FileName += ".ogg"
			if file.AudioWaveSamples == nil {
				file.AudioWaveSamples = []int{}
			}
			for i, val := range file.AudioWaveSamples {
				// Slack's waveforms are in the range 0-100, we need to convert them to 0-256
				file.AudioWaveSamples[i] = min(int(float64(val)*2.56), 256)
			}
			content.MSC1767Audio = &event.MSC1767Audio{
				Duration: content.Info.Duration,
				Waveform: file.AudioWaveSamples,
			}
			content.MSC3245Voice = &event.MSC3245Voice{}
		} else if needsMediaSize {
			destRS := dest.(io.ReadSeeker)
			_, err = destRS.Seek(0, io.SeekStart)
			if err == nil {
				cfg, _, _ := image.DecodeConfig(destRS)
				content.Info.Width, content.Info.Height = cfg.Width, cfg.Height
			}
		}
		return
	}
	var uploadErr error
RetryLoop:
	for retryCount := 0; ; retryCount++ {
		content.URL, content.File, uploadErr = intent.UploadMediaStream(ctx, portal.MXID, int64(file.Size), requireFile, reuploadFunc)
		if exhttp.IsNetworkError(uploadErr) && retryCount < 5 {
			log.Err(uploadErr).Int("retry_count", retryCount).
				Msg("Network error while transferring file from Slack, retrying in 5 seconds")
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
				uploadErr = ctx.Err()
				break RetryLoop
			}
			continue
		}
		break
	}
	if uploadErr != nil {
		if retErr != nil {
			if mc.DirectMedia && !convertAudio {
				if part := mc.directMediaFilePart(ctx, partID, file.ID, &content); part != nil {
					return part
				}
			}
			return retErr
		}
		if errors.Is(uploadErr, mautrix.MTooLarge) {
			log.Err(uploadErr).Msg("Homeserver rejected too large file")
		} else if httpErr := (mautrix.HTTPError{}); errors.As(uploadErr, &httpErr) && httpErr.IsStatus(413) {
			log.Err(uploadErr).Msg("Proxy rejected too large file")
		} else {
			log.Err(uploadErr).Msg("Failed to upload file to Matrix")
		}
		return makeErrorMessage(partID, "Failed to transfer file")
	}
	return &bridgev2.ConvertedMessagePart{
		ID:      partID,
		Type:    event.EventMessage,
		Content: &content,
	}
}

func (mc *MessageConverter) directMediaFilePart(ctx context.Context, partID networkid.PartID, fileID string, content *event.MessageEventContent) *bridgev2.ConvertedMessagePart {
	source := ctx.Value(contextKeySource).(*bridgev2.UserLogin)
	mediaID := (&slackid.DirectMediaFile{
		UserLoginID: source.ID,
		FileID:      fileID,
	}).MediaID()
	if mediaID == nil {
		return nil
	}
	mxc, err := mc.Bridge.Matrix.GenerateContentURI(ctx, mediaID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to generate direct media content URI, falling back to upload")
		return nil
	}
	content.URL = mxc
	content.File = nil
	return &bridgev2.ConvertedMessagePart{
		ID:      partID,
		Type:    event.EventMessage,
		Content: content,
	}
}

func convertSlackFileMetadata(file *slack.File) event.MessageEventContent {
	content := event.MessageEventContent{
		Info: &event.FileInfo{
			MimeType: file.Mimetype,
			Size:     file.Size,
		},
	}
	if file.OriginalW != 0 {
		content.Info.Width = file.OriginalW
	}
	if file.OriginalH != 0 {
		content.Info.Height = file.OriginalH
	}
	if file.DurationMS != 0 {
		content.Info.Duration = file.DurationMS
	}
	if file.Name != "" {
		content.Body = file.Name
	} else {
		mimeClass := strings.Split(file.Mimetype, "/")[0]
		switch mimeClass {
		case "application":
			content.Body = "file"
		default:
			content.Body = mimeClass
		}

		content.Body += exmime.ExtensionFromMimetype(file.Mimetype)
	}

	content.MsgType = mimeToMsgType(file.Mimetype)

	return content
}

func mimeToMsgType(mime string) event.MessageType {
	if strings.HasPrefix(mime, "image/") {
		return event.MsgImage
	} else if strings.HasPrefix(mime, "video/") {
		return event.MsgVideo
	} else if strings.HasPrefix(mime, "audio/") {
		return event.MsgAudio
	} else {
		return event.MsgFile
	}
}

const (
	PollPartID         networkid.PartID = "poll"
	PollVotePartPrefix                  = "vote:"
	maxPollAnswers                      = 20
)

func blockButtonPollAction(attachmentID, blockID string, button *slack.ButtonBlockElement) *slackid.PollAction {
	if button == nil || button.URL != "" || button.Text == nil || button.Confirm != nil {
		return nil
	}
	return &slackid.PollAction{
		IsBlock:      true,
		AttachmentID: attachmentID,
		BlockID:      blockID,
		ActionID:     button.ActionID,
		Type:         string(slack.METButton),
		Text:         button.Text.Text,
		Value:        button.Value,
	}
}

func blockPollActions(blocks slack.Blocks, attachmentID string) (actions []*slackid.PollAction) {
	for _, block := range blocks.BlockSet {
		switch b := block.(type) {
		case *slack.ActionBlock:
			if b.Elements == nil {
				continue
			}
			for _, element := range b.Elements.ElementSet {
				button, ok := element.(*slack.ButtonBlockElement)
				if !ok {
					continue
				}
				if act := blockButtonPollAction(attachmentID, b.BlockID, button); act != nil {
					actions = append(actions, act)
				}
			}
		case *slack.SectionBlock:
			if b.Accessory == nil {
				continue
			}
			if act := blockButtonPollAction(attachmentID, b.BlockID, b.Accessory.ButtonElement); act != nil {
				actions = append(actions, act)
			}
		}
	}
	return
}

func firstBlockText(blocks slack.Blocks) string {
	for _, block := range blocks.BlockSet {
		switch b := block.(type) {
		case *slack.HeaderBlock:
			if b.Text != nil && b.Text.Text != "" {
				return b.Text.Text
			}
		case *slack.SectionBlock:
			if b.Text != nil && b.Text.Text != "" {
				return b.Text.Text
			}
		}
	}
	return ""
}

func attachmentPollActions(att *slack.Attachment) (actions []*slackid.PollAction) {
	for _, action := range att.Actions {
		if action.Confirm != nil {
			continue
		}
		makeAction := func(text, value string) *slackid.PollAction {
			return &slackid.PollAction{
				AttachmentID: att.IDString(),
				CallbackID:   att.CallbackID,
				Name:         action.Name,
				Type:         string(action.Type),
				Text:         text,
				Value:        value,
			}
		}
		switch {
		case action.Type == "button" && action.URL == "":
			actions = append(actions, makeAction(action.Text, action.Value))
		case action.Type == "select" && (action.DataSource == "" || action.DataSource == "static"):
			for _, opt := range action.Options {
				actions = append(actions, makeAction(opt.Text, opt.Value))
			}
			for _, group := range action.OptionGroups {
				for _, opt := range group.Options {
					actions = append(actions, makeAction(fmt.Sprintf("%s: %s", group.Text, opt.Text), opt.Value))
				}
			}
		}
	}
	return
}

func (mc *MessageConverter) makePollPart(ctx context.Context, portal *bridgev2.Portal, msg *slack.Msg, botID string, isEphemeral bool) *bridgev2.ConvertedMessagePart {
	if !mc.ExtEvPolls || !isEphemeral || botID == "" || portal == nil || portal.Receiver == "" {
		return nil
	}
	meta := &slackid.PollMetadata{BotID: botID, IsEphemeral: isEphemeral}
	type attachmentActions struct {
		att     slack.Attachment
		actions []*slackid.PollAction
	}
	var perAttachment []attachmentActions
	for _, att := range msg.Attachments {
		actions := append(attachmentPollActions(&att), blockPollActions(att.Blocks, att.IDString())...)
		if len(actions) > 0 {
			perAttachment = append(perAttachment, attachmentActions{att: att, actions: actions})
		}
	}
	question := msg.Text
	if len(perAttachment) == 1 {
		if attQuestion := cmp.Or(perAttachment[0].att.Text, firstBlockText(perAttachment[0].att.Blocks)); attQuestion != "" {
			question = attQuestion
		}
		meta.Actions = append(meta.Actions, perAttachment[0].actions...)
	} else {
		for _, item := range perAttachment {
			prefix := mc.mrkdwnToPlainText(ctx, cmp.Or(item.att.Title, item.att.Text))
			for _, act := range item.actions {
				if prefix != "" {
					act.Label = fmt.Sprintf("%s: %s", prefix, act.Text)
				}
				meta.Actions = append(meta.Actions, act)
			}
		}
	}
	meta.Actions = append(meta.Actions, blockPollActions(msg.Blocks, "")...)
	if len(meta.Actions) == 0 || len(meta.Actions) > maxPollAnswers {
		return nil
	}
	if question == "" {
		question = firstBlockText(msg.Blocks)
	}
	question = cmp.Or(mc.mrkdwnToPlainText(ctx, question), "Choose an option")
	meta.Question = question
	optionsListText := make([]string, len(meta.Actions))
	optionsListHTML := make([]string, len(meta.Actions))
	msc3381Answers := make([]map[string]any, len(meta.Actions))
	for i, action := range meta.Actions {
		label := cmp.Or(action.Label, action.Text)
		optionsListText[i] = fmt.Sprintf("%d. %s", i+1, label)
		optionsListHTML[i] = fmt.Sprintf("<li>%s</li>", event.TextToHTML(label))
		msc3381Answers[i] = map[string]any{
			"id":                      strconv.Itoa(i),
			"org.matrix.msc1767.text": label,
		}
	}
	body := fmt.Sprintf("%s\n\n%s", question, strings.Join(optionsListText, "\n"))
	formattedBody := fmt.Sprintf("<p>%s</p><ol>%s</ol>", event.TextToHTML(question), strings.Join(optionsListHTML, ""))
	return &bridgev2.ConvertedMessagePart{
		ID:   PollPartID,
		Type: event.EventUnstablePollStart,
		Content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          body,
			Format:        event.FormatHTML,
			FormattedBody: formattedBody,
		},
		Extra: map[string]any{
			"org.matrix.msc1767.message": []map[string]any{
				{"mimetype": "text/html", "body": formattedBody},
				{"mimetype": "text/plain", "body": body},
			},
			"org.matrix.msc3381.poll.start": map[string]any{
				"kind":           "org.matrix.msc3381.poll.disclosed",
				"max_selections": 1,
				"question": map[string]any{
					"org.matrix.msc1767.text": question,
				},
				"answers": msc3381Answers,
			},
		},
		DBMetadata: &slackid.MessageMetadata{Poll: meta},
	}
}
