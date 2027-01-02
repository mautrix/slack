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
	resolvedMsg, fileNotices, fileErrs := resolveMessageFiles(ctx, client, msg, nil)
	textPart := mc.makeTextPart(ctx, resolvedMsg, portal, intent, client)
	if textPart != nil {
		output.Parts = append(output.Parts, textPart)
	}
	for i, file := range resolvedMsg.Files {
		if isDeletedFile(&file) || isCanvas(&file) {
			continue
		}
		partID := slackid.MakePartID(slackid.PartTypeFile, i, file.ID)
		if fileErrs[i] != nil {
			output.Parts = append(output.Parts, makeErrorMessage(partID, "Failed to fetch Slack Connect file"))
			continue
		} else if fileNotices[i] != "" {
			output.Parts = append(output.Parts, makeErrorMessage(partID, fileNotices[i]))
			continue
		}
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
) (*bridgev2.ConvertedEdit, error) {
	editTargetPart := existing[0]
	if textPartIdx := slices.IndexFunc(existing, func(part *database.Message) bool { return part.PartID == "" }); textPartIdx >= 0 {
		editTargetPart = existing[textPartIdx]
	}
	meta := editTargetPart.Metadata.(*slackid.MessageMetadata)
	fileDeleteOnly := false
	if msg.SubType != "tombstone" && msg.Edited != nil && meta.LastEditTS >= msg.Edited.Timestamp {
		if meta.LastEditTS == msg.Edited.Timestamp && origMsg != nil && sameEdited(msg.Edited, origMsg.Edited) {
			fileDeleteOnly = true
		} else {
			return nil, fmt.Errorf(
				"%w: last bridged edit is same as or newer than this one (%s >= %s)",
				bridgev2.ErrIgnoringRemoteEvent, meta.LastEditTS, msg.Edited.Timestamp,
			)
		}
	}
	ctx = context.WithValue(ctx, contextKeyPortal, portal)
	ctx = context.WithValue(ctx, contextKeySource, source)
	client := source.Client.(SlackClientProvider).GetClient()
	output := &bridgev2.ConvertedEdit{}
	existingMap := make(map[networkid.PartID]*database.Message, len(existing))
	blockPartIDs := imageBlockPartIDs(msg.Blocks)
	for _, part := range existing {
		existingMap[part.PartID] = part
		if fileDeleteOnly {
			continue
		}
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
	checkExistingConnectFiles := (origMsg == nil && msg.Edited == nil) || (origMsg != nil && msg.Text == origMsg.Text && sameEdited(msg.Edited, origMsg.Edited))
	mergeIntoTextPart := editTargetPart.PartID == "" && (meta.CaptionMerged || editTargetPart.HasFakeMXID())
	resolvedMsg, fileNotices, fileErrs := resolveMessageFiles(ctx, client, msg, func(i int, file *slack.File) bool {
		if file.FileAccess != "check_file_info" {
			return true
		}
		_, ok := existingMap[slackid.MakePartID(slackid.PartTypeFile, i, file.ID)]
		if ok {
			return checkExistingConnectFiles || editTargetPart.PartID != ""
		}
		return mergeIntoTextPart || (!fileDeleteOnly && editTargetPart.PartID == "")
	})
	hasImageAttachment := slices.ContainsFunc(resolvedMsg.Attachments, func(att slack.Attachment) bool {
		return isImageAttachment(&att)
	})
	modifiedPart := mc.makeTextPart(ctx, resolvedMsg, portal, intent, client)
	liveNonCanvasFiles := 0
	for _, file := range resolvedMsg.Files {
		if !isDeletedFile(&file) && !isCanvas(&file) {
			liveNonCanvasFiles++
		}
	}
	shouldMergeIntoTextPart := editTargetPart.PartID == "" && (meta.CaptionMerged || (editTargetPart.HasFakeMXID() && liveNonCanvasFiles == 1))
	var addedParts []*bridgev2.ConvertedMessagePart
	captionMerged := false
	mergedFileIntoTarget := false
	for i, file := range resolvedMsg.Files {
		if isCanvas(&file) {
			continue
		}
		partID := slackid.MakePartID(slackid.PartTypeFile, i, file.ID)
		existingPart, ok := existingMap[partID]
		if isDeletedFile(&file) {
			if ok {
				output.DeletedParts = append(output.DeletedParts, existingPart)
			}
			continue
		}
		if !mergedFileIntoTarget && (shouldMergeIntoTextPart || (editTargetPart.PartID != "" && (modifiedPart != nil || meta.CaptionMerged))) {
			if editTargetPart.PartID != "" {
				if !ok {
					continue
				}
				editTargetPart = existingPart
			}
			if fileErrs[i] != nil {
				if fileDeleteOnly {
					return nil, fmt.Errorf("%w: failed to fetch Slack Connect file info: %w", bridgev2.ErrIgnoringRemoteEvent, fileErrs[i])
				}
				return nil, fmt.Errorf("failed to fetch Slack Connect file info: %w", fileErrs[i])
			}
			targetMeta := editTargetPart.Metadata.(*slackid.MessageMetadata)
			if fileDeleteOnly && targetMeta.CaptionMerged {
				mergedFileIntoTarget = true
				captionMerged = true
				continue
			}
			var filePart *bridgev2.ConvertedMessagePart
			if fileNotices[i] != "" {
				filePart = makeErrorMessage(partID, fileNotices[i])
			} else {
				filePart = mc.slackFileToMatrix(ctx, portal, intent, client, partID, &file)
			}
			hadText := modifiedPart != nil
			modifiedPart = bridgev2.MergeCaption(modifiedPart, filePart)
			mergedFileIntoTarget = true
			captionMerged = editTargetPart.PartID == "" || hadText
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
		if editTargetPart.PartID != "" && !mergedFileIntoTarget {
			if !fileDeleteOnly || slices.Contains(output.DeletedParts, editTargetPart) {
				if msg.Edited != nil {
					modifiedPart.DBMetadata = &slackid.MessageMetadata{LastEditTS: msg.Edited.Timestamp}
				}
				addedParts = append(addedParts, modifiedPart)
			}
		} else {
			targetMeta := editTargetPart.Metadata.(*slackid.MessageMetadata)
			captionChanged := !hasImageAttachment && targetMeta.CaptionMerged != captionMerged
			if !fileDeleteOnly || captionChanged || editTargetPart.HasFakeMXID() {
				editPart := modifiedPart.ToEditPart(editTargetPart)
				if !hasImageAttachment {
					targetMeta.CaptionMerged = captionMerged
				}
				if msg.Edited != nil {
					targetMeta.LastEditTS = msg.Edited.Timestamp
				} else {
					if editPart.TopLevelExtra == nil {
						editPart.TopLevelExtra = make(map[string]any)
					}
					editPart.TopLevelExtra["com.beeper.dont_render_edited"] = true
				}
				output.ModifiedParts = append(output.ModifiedParts, editPart)
			}
		}
	} else if !mergedFileIntoTarget && editTargetPart.PartID == "" && !editTargetPart.HasFakeMXID() &&
		(!fileDeleteOnly || meta.CaptionMerged) &&
		(!meta.CaptionMerged || !hasImageAttachment) &&
		!slices.ContainsFunc(fileErrs, func(err error) bool { return err != nil }) {
		output.DeletedParts = append(output.DeletedParts, editTargetPart)
	}
	if !fileDeleteOnly {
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
	}
	if len(addedParts) > 0 {
		output.AddedParts = &bridgev2.ConvertedMessage{Parts: addedParts}
		if msg.ThreadTimestamp != "" && msg.ThreadTimestamp != msg.Timestamp {
			teamID, channelID := slackid.ParsePortalID(portal.ID)
			output.AddedParts.ThreadRoot = ptr.Ptr(slackid.MakeMessageID(teamID, channelID, msg.ThreadTimestamp))
		}
	}
	if fileDeleteOnly && len(output.ModifiedParts) == 0 && len(output.DeletedParts) == 0 && output.AddedParts == nil {
		return nil, fmt.Errorf("%w: no message changes to bridge", bridgev2.ErrIgnoringRemoteEvent)
	}
	return output, nil
}

func sameEdited(a, b *slack.Edited) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func isDeletedFile(file *slack.File) bool {
	return file.Mode == "tombstone" || file.FileAccess == "file_not_found"
}

func slackFileUnavailableMessage(file *slack.File) string {
	if file.Mode == "hidden_by_limit" {
		return "File is hidden by workspace history limit"
	}
	return slackConnectUnavailableMessage(file.FileAccess)
}

func slackConnectUnavailableMessage(code string) string {
	switch code {
	case "access_denied", "not_visible",
		"canvas_disabled_file_team", "canvas_disabled_user_team", "canvas_globally_disabled",
		"slack_connect_canvas_sharing_blocked", "slack_connect_lists_sharing_blocked", "slack_connect_lists_team_blocked",
		"template_not_visible":
		return "You don't have access to this file"
	case "hidden_by_limit":
		return "File is hidden by workspace history limit"
	default:
		return ""
	}
}

func resolveSlackFile(ctx context.Context, client *slack.Client, file *slack.File) (*slack.File, string, error) {
	if isDeletedFile(file) {
		return nil, "", nil
	}
	if unavailable := slackFileUnavailableMessage(file); unavailable != "" {
		return nil, unavailable, nil
	}
	if file.FileAccess != "check_file_info" {
		return file, "", nil
	}
	connectFile, _, _, err := client.GetFileInfoContext(ctx, file.ID, 0, 0)
	if err != nil {
		var respErr slack.SlackErrorResponse
		if errors.As(err, &respErr) {
			switch respErr.Err {
			case "file_deleted", "file_not_found":
				zerolog.Ctx(ctx).Debug().Str("file_id", file.ID).Str("slack_error", respErr.Err).Msg("Slack Connect file was deleted")
				return nil, "", nil
			default:
				if unavailable := slackConnectUnavailableMessage(respErr.Err); unavailable != "" {
					zerolog.Ctx(ctx).Debug().Str("file_id", file.ID).Str("slack_error", respErr.Err).Msg("Slack Connect file is not accessible")
					return nil, unavailable, nil
				}
			}
		}
		return nil, "", err
	}
	if isDeletedFile(connectFile) {
		return nil, "", nil
	}
	if unavailable := slackFileUnavailableMessage(connectFile); unavailable != "" {
		return nil, unavailable, nil
	}
	return connectFile, "", nil
}

func resolveMessageFiles(
	ctx context.Context,
	client *slack.Client,
	msg *slack.Msg,
	shouldResolve func(int, *slack.File) bool,
) (*slack.Msg, []string, []error) {
	if len(msg.Files) == 0 {
		return msg, nil, nil
	}
	resolvedFiles := slices.Clone(msg.Files)
	notices := make([]string, len(resolvedFiles))
	errs := make([]error, len(resolvedFiles))
	for i := range resolvedFiles {
		file := &resolvedFiles[i]
		if isDeletedFile(file) || isCanvas(file) {
			continue
		}
		if shouldResolve != nil && !shouldResolve(i, file) {
			continue
		}
		resolved, unavailableMsg, err := resolveSlackFile(ctx, client, file)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("file_id", file.ID).Msg("Failed to fetch slack connect file info")
			errs[i] = err
		} else if unavailableMsg != "" {
			notices[i] = unavailableMsg
		} else if resolved == nil {
			file.Mode = "tombstone"
		} else {
			*file = *resolved
		}
	}
	resolvedMsg := *msg
	resolvedMsg.Files = resolvedFiles
	return &resolvedMsg, notices, errs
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

func (mc *MessageConverter) makeTextPart(ctx context.Context, msg *slack.Msg, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, client *slack.Client) *bridgev2.ConvertedMessagePart {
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
	}
	renderedCanvases := make(exmaps.Set[string])
	for _, block := range msg.Blocks.BlockSet {
		if richText, ok := block.(*slack.RichTextBlock); ok {
			collectCanvasElementIDs(richText.Elements, renderedCanvases)
		}
	}
	for _, file := range msg.Files {
		if renderedCanvases.Has(file.ID) || isDeletedFile(&file) || !isCanvas(&file) {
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
