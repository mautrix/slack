// mautrix-slack - A Matrix-Slack puppeting bridge.
// Copyright (C) 2022 Max Sandholm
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
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/slack-go/slack"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-slack/pkg/emoji"
	"go.mau.fi/mautrix-slack/pkg/msgconv/mrkdwn"
	"go.mau.fi/mautrix-slack/pkg/slackid"
)

func (mc *MessageConverter) downloadExternalImage(ctx context.Context, addr string) ([]byte, error) {
	wrappedURL := &url.URL{
		Scheme: "https",
		Host:   "slack-imgs.com",
		Path:   "/",
		RawQuery: (&url.Values{
			"c":   {"1"},
			"o1":  {"ro"},
			"url": {addr},
		}).Encode(),
	}
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, wrappedURL.String(), nil); err != nil {
		return nil, fmt.Errorf("failed to prepare request: %w", err)
	} else if resp, err := mc.HTTP.Do(req); err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	} else if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code %d", resp.StatusCode)
	} else if bytes, err := io.ReadAll(resp.Body); err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	} else {
		return bytes, nil
	}
}

func (mc *MessageConverter) renderImageBlock(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, imageURL string) (*bridgev2.ConvertedMessagePart, error) {
	bytes, err := mc.downloadExternalImage(ctx, imageURL)
	if err != nil {
		return nil, fmt.Errorf("failed to download media: %w", err)
	}
	filename := strings.Split(path.Base(imageURL), "?")[0]
	mimetype := http.DetectContentType(bytes)
	content := event.MessageEventContent{
		MsgType: event.MsgImage,
		Body:    filename,
		Info: &event.FileInfo{
			MimeType: mimetype,
			Size:     len(bytes),
		},
	}
	err = mc.uploadMedia(ctx, portal, intent, bytes, &content)
	if err != nil {
		return nil, fmt.Errorf("failed to reupload media: %w", err)
	}
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: &content,
	}, nil
}

var escapedSlackTagRegex = regexp.MustCompile(`&lt;((?:@[UW]|#[CG]|!subteam\^S)[A-Z0-9]+(?:\|[^&]*)?)&gt;`)

func (mc *MessageConverter) convertLinkPreviewTitle(ctx context.Context, title string) string {
	if escapedSlackTagRegex.MatchString(title) {
		return mc.mrkdwnToPlainText(ctx, escapedSlackTagRegex.ReplaceAllString(title, "<$1>"))
	}
	return emoji.ReplaceShortcodesWithUnicode(html.UnescapeString(title))
}

func (mc *MessageConverter) attachmentToURLPreview(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, attachment slack.Attachment) *event.BeeperLinkPreview {
	var mxc id.ContentURIString
	var file *event.EncryptedFileInfo
	var imageMime string
	imageURL := attachment.ImageURL
	imageSize := attachment.ImageBytes
	imageWidth := attachment.ImageWidth
	imageHeight := attachment.ImageHeight
	if imageURL == "" {
		imageURL = attachment.ThumbURL
		imageSize = 0
		imageWidth = attachment.ThumbWidth
		imageHeight = attachment.ThumbHeight
	}
	if imageURL != "" {
		bytes, err := mc.downloadExternalImage(ctx, imageURL)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to download link preview image")
		} else {
			imageMime = http.DetectContentType(bytes)
			mxc, file, err = intent.UploadMedia(ctx, portal.MXID, bytes, path.Base(imageURL), imageMime)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to reupload link preview image")
			}
		}
	}
	return &event.BeeperLinkPreview{
		LinkPreview: event.LinkPreview{
			CanonicalURL: attachment.FromURL,
			Title:        mc.convertLinkPreviewTitle(ctx, attachment.Title),
			SiteName:     attachment.ServiceName,
			Type:         "website",
			Description:  mc.mrkdwnToPlainText(ctx, attachment.Text),
			ImageURL:     mxc,
			ImageSize:    event.IntOrString(imageSize),
			ImageWidth:   event.IntOrString(imageWidth),
			ImageHeight:  event.IntOrString(imageHeight),
			ImageType:    imageMime,
		},
		MatchedURL:      attachment.OriginalURL,
		ImageEncryption: file,
	}
}

func (mc *MessageConverter) mrkdwnToMatrixHtml(ctx context.Context, inputMrkdwn string, mentions *event.Mentions) string {
	output, _ := mc.SlackMrkdwnParser.Parse(ctx, inputMrkdwn, mentions)
	return output
}

func plainTextConverter(text string, _ format.Context) string {
	return text
}

var plainTextHTMLParser = &format.HTMLParser{
	TabsToSpaces:           4,
	Newline:                "\n",
	HorizontalLine:         "\n---\n",
	BoldConverter:          plainTextConverter,
	ItalicConverter:        plainTextConverter,
	StrikethroughConverter: plainTextConverter,
	MonospaceConverter:     plainTextConverter,
	PillConverter: func(displayname, mxid, eventID string, ctx format.Context) string {
		if eventID == "" && len(mxid) > 0 && displayname != "" && displayname != mxid {
			switch mxid[0] {
			case '@':
				return "@" + displayname
			case '!', '#':
				return displayname
			}
		}
		return format.DefaultPillConverter(displayname, mxid, eventID, ctx)
	},
}

func (mc *MessageConverter) mrkdwnToPlainText(ctx context.Context, inputMrkdwn string) string {
	return plainTextHTMLParser.Parse(mc.mrkdwnToMatrixHtml(ctx, inputMrkdwn, &event.Mentions{}), format.NewContext(ctx))
}

func (mc *MessageConverter) renderSlackTextBlock(ctx context.Context, block slack.TextBlockObject, mentions *event.Mentions) string {
	if block.Type == slack.PlainTextType {
		return event.TextToHTML(block.Text)
	} else if block.Type == slack.MarkdownType {
		return mc.mrkdwnToMatrixHtml(ctx, block.Text, mentions)
	} else {
		return ""
	}
}

func openingTags(out io.StringWriter, style *slack.RichTextSectionTextStyle) {
	if style == nil {
		return
	}
	if style.Bold {
		_, _ = out.WriteString("<strong>")
	}
	if style.Italic {
		_, _ = out.WriteString("<em>")
	}
	if style.Strike {
		_, _ = out.WriteString("<del>")
	}
	if style.Code {
		_, _ = out.WriteString("<code>")
	}
}

func closingTags(out io.StringWriter, style *slack.RichTextSectionTextStyle) {
	if style == nil {
		return
	}
	if style.Code {
		_, _ = out.WriteString("</code>")
	}
	if style.Strike {
		_, _ = out.WriteString("</del>")
	}
	if style.Italic {
		_, _ = out.WriteString("</em>")
	}
	if style.Bold {
		_, _ = out.WriteString("</strong>")
	}
}

func (mc *MessageConverter) getTeamDomain(ctx context.Context) string {
	if mc.Bridge == nil {
		return ""
	}
	source, _ := ctx.Value(contextKeySource).(*bridgev2.UserLogin)
	if source == nil {
		return ""
	}
	teamID, _ := slackid.ParseUserLoginID(source.ID)
	if teamID == "" {
		return ""
	}
	teamPortalKey := networkid.PortalKey{
		ID: slackid.MakeTeamPortalID(teamID),
	}
	if mc.Bridge.Config.SplitPortals {
		teamPortalKey.Receiver = source.ID
	}
	teamPortal, err := mc.Bridge.GetExistingPortalByKey(ctx, teamPortalKey)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get team portal for Slack message mention")
		return ""
	} else if teamPortal == nil || teamPortal.Metadata == nil {
		return ""
	}
	return teamPortal.Metadata.(*slackid.PortalMetadata).TeamDomain
}

func (mc *MessageConverter) renderMessageMention(ctx context.Context, mention *slack.RichTextSectionMessageMentionElement) string {
	var channelName string
	if mention.ChannelID != "" && ctx.Value(contextKeySource) != nil && mc.Bridge != nil {
		_, _, channelName = mc.GetMentionedRoomInfo(ctx, mention.ChannelID)
	}
	if channelName == "" && mention.ChannelID != "" {
		channelName = "#" + mention.ChannelID
	}

	var authorName string
	if mention.AuthorID != "" && ctx.Value(contextKeySource) != nil && mc.Bridge != nil {
		_, authorName = mc.GetMentionedUserInfo(ctx, mention.AuthorID)
	}

	linkText := "Slack message"
	switch {
	case mention.Text != "" && (mention.Text != mention.URL || (authorName == "" && channelName == "")):
		linkText = mention.Text
	case authorName != "" && channelName != "":
		linkText = fmt.Sprintf("%s in %s", authorName, channelName)
	case channelName != "":
		linkText = fmt.Sprintf("message in %s", channelName)
	case authorName != "":
		linkText = fmt.Sprintf("%s's message", authorName)
	}

	mentionLink := mention.URL
	if matrixURL := mc.GetMentionedMessageURL(ctx, mention.ChannelID, mention.MessageTS); matrixURL != "" {
		mentionLink = matrixURL
	} else if mentionLink == "" {
		if teamDomain := mc.getTeamDomain(ctx); teamDomain != "" {
			timestampWithoutDot := strings.ReplaceAll(mention.MessageTS, ".", "")
			mentionLink = fmt.Sprintf("https://%s.slack.com/archives/%s/p%s", teamDomain, mention.ChannelID, timestampWithoutDot)
		}
	}

	var htmlText strings.Builder
	openingTags(&htmlText, mention.Style)
	if mentionLink != "" {
		_, _ = fmt.Fprintf(
			&htmlText,
			`<a href="%s">%s</a>`,
			html.EscapeString(mentionLink),
			html.EscapeString(linkText),
		)
	} else {
		htmlText.WriteString(html.EscapeString(linkText))
	}
	closingTags(&htmlText, mention.Style)
	return htmlText.String()
}

func (mc *MessageConverter) renderRichTextSectionElements(
	ctx context.Context, elements []slack.RichTextSectionElement, mentions *event.Mentions, plainNewlines bool,
) string {
	textToHTML := event.TextToHTML
	if plainNewlines {
		textToHTML = html.EscapeString
	}
	var htmlText strings.Builder
	for _, element := range elements {
		switch e := element.(type) {
		case *slack.RichTextSectionTextElement:
			openingTags(&htmlText, e.Style)
			htmlText.WriteString(textToHTML(e.Text))
			closingTags(&htmlText, e.Style)
		case *slack.RichTextSectionUserElement:
			mxid, name := mc.GetMentionedUserInfo(ctx, e.UserID)
			mentions.Add(mxid)
			openingTags(&htmlText, e.Style)
			mrkdwn.UserMentionToHTML(&htmlText, e.UserID, mxid, name)
			closingTags(&htmlText, e.Style)
		case *slack.RichTextSectionChannelElement:
			mxid, alias, name := mc.GetMentionedRoomInfo(ctx, e.ChannelID)
			openingTags(&htmlText, e.Style)
			mrkdwn.RoomMentionToHTML(&htmlText, e.ChannelID, mxid, alias, name, mc.ServerName)
			closingTags(&htmlText, e.Style)
		case *slack.RichTextSectionUserGroupElement:
			name, mentionedUsers := mc.GetMentionedUserGroupInfo(ctx, e.UsergroupID)
			for _, userID := range mentionedUsers {
				mentions.Add(userID)
			}
			openingTags(&htmlText, e.Style)
			mrkdwn.UserGroupMentionToHTML(&htmlText, e.UsergroupID, name)
			closingTags(&htmlText, e.Style)
		case *slack.RichTextSectionLinkElement:
			var linkText string
			if e.Text != "" {
				linkText = e.Text
			} else {
				linkText = e.URL
			}
			openingTags(&htmlText, e.Style)
			_, _ = fmt.Fprintf(&htmlText, `<a href="%s">%s</a>`, html.EscapeString(e.URL), textToHTML(linkText))
			closingTags(&htmlText, e.Style)
		case *slack.RichTextSectionBroadcastElement:
			mentions.Room = true
			htmlText.WriteString("@" + html.EscapeString(string(e.Range)))
		case *slack.RichTextSectionEmojiElement:
			openingTags(&htmlText, e.Style)
			if e.Unicode != "" {
				codepoints := strings.Split(e.Unicode, "-")
				for _, codepoint := range codepoints {
					codepointInt, _ := strconv.ParseInt(codepoint, 16, 32)
					htmlText.WriteString(html.EscapeString(string(rune(codepointInt))))
				}
			} else {
				sc := ctx.Value(contextKeySource).(*bridgev2.UserLogin).Client.(SlackClientProvider)
				emoji, isImage := sc.GetEmoji(ctx, e.Name)
				if isImage {
					htmlText.WriteString(fmt.Sprintf(`<img data-mx-emoticon src="%[1]s" alt=":%[2]s:" title=":%[2]s:" height="32"/>`, html.EscapeString(emoji), html.EscapeString(e.Name)))
				} else {
					htmlText.WriteString(html.EscapeString(emoji))
				}
			}
			closingTags(&htmlText, e.Style)
		case *slack.RichTextSectionColorElement:
			htmlText.WriteString(html.EscapeString(e.Value))
		case *slack.RichTextSectionDateElement:
			mrkdwn.DateToHTML(&htmlText, e.Timestamp.Time(), e.Format, ptr.Val(e.URL))
		case *slack.RichTextSectionMessageMentionElement:
			htmlText.WriteString(mc.renderMessageMention(ctx, e))
		case *slack.RichTextSectionCanvasElement:
			file := &slack.File{ID: e.FileID}
			msgFiles, _ := ctx.Value(contextKeyMessageFiles).([]slack.File)
			for i := range msgFiles {
				if msgFiles[i].ID == e.FileID {
					file = &msgFiles[i]
					break
				}
			}
			client := ctx.Value(contextKeySource).(*bridgev2.UserLogin).Client.(SlackClientProvider).GetClient()
			htmlText.WriteString(mc.renderCanvasLink(ctx, client, file))
		case *slack.RichTextSectionAttachmentMentionElement:
			linkText := e.Text
			if linkText == "" {
				linkText = e.URL
			}
			openingTags(&htmlText, e.Style)
			_, _ = fmt.Fprintf(&htmlText, `<a href="%s">%s</a>`, html.EscapeString(e.URL), textToHTML(linkText))
			closingTags(&htmlText, e.Style)
		default:
			zerolog.Ctx(ctx).Debug().
				Type("section_type", e).
				Str("section_type_name", string(e.RichTextSectionElementType())).
				Msg("Unsupported Slack rich text section")
		}
	}
	return htmlText.String()
}

func (mc *MessageConverter) renderSlackBlock(ctx context.Context, block slack.Block, mentions *event.Mentions) (string, bool) {
	switch b := block.(type) {
	case *slack.HeaderBlock:
		return fmt.Sprintf("<h1>%s</h1>", mc.renderSlackTextBlock(ctx, *b.Text, mentions)), false
	case *slack.DividerBlock:
		return "<hr>", false
	case *slack.SectionBlock:
		var htmlParts []string
		if b.Text != nil {
			htmlParts = append(htmlParts, mc.renderSlackTextBlock(ctx, *b.Text, mentions))
		}
		if len(b.Fields) > 0 {
			var fieldTable strings.Builder
			fieldTable.WriteString("<table>")
			for i, field := range b.Fields {
				if i%2 == 0 {
					fieldTable.WriteString("<tr>")
				}
				fieldTable.WriteString(fmt.Sprintf("<td>%s</td>", mc.mrkdwnToMatrixHtml(ctx, field.Text, mentions)))
				if i%2 != 0 || i == len(b.Fields)-1 {
					fieldTable.WriteString("</tr>")
				}
			}
			fieldTable.WriteString("</table>")
			htmlParts = append(htmlParts, fieldTable.String())
		}
		return strings.Join(htmlParts, "<br>"), false
	case *slack.RichTextBlock:
		var buf strings.Builder
		mc.renderSlackRichTextElements(ctx, b.Elements, mentions, 0, &buf)
		return format.UnwrapSingleParagraph(buf.String()), false
	case *slack.TableBlock:
		return mc.renderSlackTable(ctx, b, mentions), false
	case *slack.ContextBlock:
		var htmlText strings.Builder
		var unsupported bool = false
		for _, element := range b.ContextElements.Elements {
			if mrkdwnElem, ok := element.(*slack.TextBlockObject); ok {
				htmlText.WriteString(fmt.Sprintf("<sup>%s</sup>", mc.mrkdwnToMatrixHtml(ctx, mrkdwnElem.Text, mentions)))
			} else if _, isImage := element.(*slack.ImageBlockElement); !isImage {
				zerolog.Ctx(ctx).Debug().
					Type("element_type", element).
					Str("element_type_name", string(element.MixedElementType())).
					Msg("Unsupported Slack block element")
				htmlText.WriteString("<i>Slack message contains unsupported elements.</i>")
				unsupported = true
			}
		}
		if htmlText.Len() == 0 && len(b.ContextElements.Elements) > 0 {
			return "<i>Slack message contains unsupported elements.</i>", true
		}
		return htmlText.String(), unsupported
	case *slack.ActionBlock:
		return mc.renderSlackActionBlock(ctx, b, mentions)
	default:
		zerolog.Ctx(ctx).Debug().
			Type("block_type", b).
			Str("block_type_name", string(b.BlockType())).
			Msg("Unsupported Slack block")
		return "<i>Slack message contains unsupported elements.</i>", true
	}
}

func (mc *MessageConverter) renderSlackActionBlock(ctx context.Context, block *slack.ActionBlock, mentions *event.Mentions) (string, bool) {
	var buttons []string
	addButtonText := false
	unsupported := false
	if block.Elements != nil {
		for _, element := range block.Elements.ElementSet {
			var label *slack.TextBlockObject
			var url string
			switch e := element.(type) {
			case *slack.ButtonBlockElement:
				label, url = e.Text, e.URL
			case *slack.WorkflowButtonBlockElement:
				label = e.Text
			default:
				zerolog.Ctx(ctx).Debug().
					Type("element_type", e).
					Str("element_type_name", string(e.ElementType())).
					Msg("Unsupported Slack action element")
				unsupported = true
				continue
			}
			if label == nil {
				continue
			}
			labelHTML := mc.renderSlackTextBlock(ctx, *label, mentions)
			if url != "" {
				buttons = append(buttons, fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(url), labelHTML))
			} else {
				buttons = append(buttons, fmt.Sprintf("&lt;%s&gt;", labelHTML))
				addButtonText = true
			}
		}
	}
	if len(buttons) == 0 {
		return "<i>Slack message contains unsupported elements.</i>", true
	}
	htmlText := strings.Join(buttons, " - ")
	if addButtonText || unsupported {
		htmlText += "<br>Use the Slack app to click buttons"
	}
	return htmlText, false
}

func getBlockquoteDepth(rawElem slack.RichTextElement) int {
	switch elem := rawElem.(type) {
	case *slack.RichTextSection:
		return 0
	case *slack.RichTextPreformatted:
		return elem.Border
	case *slack.RichTextQuote:
		return elem.Border + 1
	case *slack.RichTextList:
		return elem.Border
	default:
		return 0
	}
}

func acceptListNest(elem slack.RichTextElement, minDepth int, typeAtMinDepth slack.RichTextListElementType) bool {
	list, ok := elem.(*slack.RichTextList)
	return ok && list.Indent >= minDepth && (list.Indent > minDepth || list.Style == typeAtMinDepth)
}

func (mc *MessageConverter) renderSlackRichTextLists(
	ctx context.Context,
	lists []*slack.RichTextList,
	mentions *event.Mentions,
	into *strings.Builder,
) {
	listStyles := []string{"1", "a", "i"}
	firstList := lists[0]
	style := listStyles[firstList.Indent%len(listStyles)]
	offset := firstList.Offset + 1
	if firstList.Style == slack.RTEListOrdered {
		if offset > 1 {
			_, _ = fmt.Fprintf(into, `<ol start="%d" type="%s">`, offset, style)
		} else {
			_, _ = fmt.Fprintf(into, `<ol type="%s">`, style)
		}
		defer into.WriteString("</ol>")
	} else {
		into.WriteString("<ul>")
		defer into.WriteString("</ul>")
	}
	for i := 0; i < len(lists); i++ {
		list := lists[i]
		if list.Indent > firstList.Indent {
			var subLists []*slack.RichTextList
			for ; i < len(lists) && lists[i].Indent > firstList.Indent; i++ {
				subLists = append(subLists, lists[i])
			}
			i--
			mc.renderSlackRichTextLists(ctx, subLists, mentions, into)
		} else {
			if i != 0 {
				into.WriteString("</li>")
			}
			for j, listItem := range list.Elements {
				if j == 0 && list.Offset+1 != offset {
					offset = list.Offset + 1
					_, _ = fmt.Fprintf(into, `<li value="%d">`, offset)
				} else {
					into.WriteString("<li>")
				}
				into.WriteString(mc.renderSlackRichTextElement(ctx, 1, listItem, mentions))
				if j < len(list.Elements)-1 {
					into.WriteString("</li>")
				}
				offset++
			}
		}
	}
	into.WriteString("</li>")
}

func (mc *MessageConverter) renderSlackRichTextElements(
	ctx context.Context,
	elements []slack.RichTextElement,
	mentions *event.Mentions,
	existingBQDepth int,
	into *strings.Builder,
) {
	for i := 0; i < len(elements); i++ {
		bqDepth := getBlockquoteDepth(elements[i])
		if bqDepth-existingBQDepth > 0 {
			into.WriteString("<blockquote>")
			var subElements []slack.RichTextElement
			for ; i < len(elements) && getBlockquoteDepth(elements[i]) >= bqDepth; i++ {
				subElements = append(subElements, elements[i])
			}
			i--
			mc.renderSlackRichTextElements(ctx, subElements, mentions, bqDepth, into)
			into.WriteString("</blockquote>")
			continue
		}
		firstList, ok := elements[i].(*slack.RichTextList)
		if ok {
			var subLists []*slack.RichTextList
			for ; i < len(elements) && acceptListNest(elements[i], firstList.Indent, firstList.Style); i++ {
				subLists = append(subLists, elements[i].(*slack.RichTextList))
			}
			i--
			mc.renderSlackRichTextLists(ctx, subLists, mentions, into)
			continue
		}
		into.WriteString(mc.renderSlackRichTextElement(ctx, len(elements), elements[i], mentions))
	}
}

func (mc *MessageConverter) renderSlackRichTextElement(ctx context.Context, numElements int, element slack.RichTextElement, mentions *event.Mentions) string {
	switch e := element.(type) {
	case *slack.RichTextSection:
		children := mc.renderRichTextSectionElements(ctx, e.Elements, mentions, false)
		if numElements == 1 {
			return children
		}
		return fmt.Sprintf("<p>%s</p>", children)
	case *slack.RichTextPreformatted:
		children := mc.renderRichTextSectionElements(ctx, e.Elements, mentions, true)
		class := ""
		if e.Language != "" {
			class = fmt.Sprintf(` class="language-%s"`, html.EscapeString(e.Language))
		}
		return fmt.Sprintf("<pre><code%s>%s</code></pre>", class, children)
	case *slack.RichTextQuote:
		return mc.renderRichTextSectionElements(ctx, e.Elements, mentions, false)
	case *slack.RichTextList:
		panic("renderSlackRichTextElement should not be called with RichTextList")
	default:
		zerolog.Ctx(ctx).Debug().Type("element_type", e).Msg("Unsupported Slack rich text element")
		return fmt.Sprintf("<i>Unsupported section %s in Slack text.</i>", html.EscapeString(string(e.RichTextElementType())))
	}
}

func (mc *MessageConverter) blocksToHTML(ctx context.Context, blocks slack.Blocks, alwaysWrap bool, mentions *event.Mentions) string {
	var htmlText strings.Builder

	if len(blocks.BlockSet) == 1 && !alwaysWrap {
		// don't wrap in <p> tag if there's only one block
		text, _ := mc.renderSlackBlock(ctx, blocks.BlockSet[0], mentions)
		htmlText.WriteString(text)
	} else {
		var lastBlockWasUnsupported bool = false
		for _, block := range blocks.BlockSet {
			text, unsupported := mc.renderSlackBlock(ctx, block, mentions)
			if _, isTable := block.(*slack.TableBlock); isTable {
				// A table can't go inside <p>.
				htmlText.WriteString(text)
			} else if !(unsupported && lastBlockWasUnsupported) {
				htmlText.WriteString(fmt.Sprintf("<p>%s</p>", text))
			}
			lastBlockWasUnsupported = unsupported
		}
	}

	return htmlText.String()
}

func (mc *MessageConverter) trySlackBlocksToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, blocks slack.Blocks, attachments []slack.Attachment) *bridgev2.ConvertedMessagePart {
	converted, err := mc.slackBlocksToMatrix(ctx, portal, intent, blocks, attachments)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to render Slack blocks")
		return &bridgev2.ConvertedMessagePart{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    "Failed to convert Slack message blocks",
			},
		}
	}
	return converted
}

func isImageAttachment(att *slack.Attachment) bool {
	return att.Title == "" &&
		att.Fields == nil &&
		att.Text == "" &&
		att.AuthorName == "" &&
		len(att.Blocks.BlockSet) == 1 &&
		att.Blocks.BlockSet[0].BlockType() == slack.MBTImage
}

func (mc *MessageConverter) renderAttachmentFallback(ctx context.Context, attachment slack.Attachment, mentions *event.Mentions) string {
	var attachParts []string
	if attachment.AuthorName != "" {
		if attachment.AuthorLink != "" {
			attachParts = append(attachParts, fmt.Sprintf("<b><a href=\"%s\">%s</a></b>",
				html.EscapeString(attachment.AuthorLink), html.EscapeString(attachment.AuthorName)))
		} else {
			attachParts = append(attachParts, fmt.Sprintf("<b>%s</b>", html.EscapeString(attachment.AuthorName)))
		}
	}
	if attachment.Title != "" {
		title := mc.mrkdwnToMatrixHtml(ctx, attachment.Title, mentions)
		if attachment.TitleLink != "" {
			attachParts = append(attachParts, fmt.Sprintf("<b><a href=\"%s\">%s</a></b>",
				html.EscapeString(attachment.TitleLink), title))
		} else {
			attachParts = append(attachParts, fmt.Sprintf("<b>%s</b>", title))
		}
	}
	if attachment.Text != "" {
		attachParts = append(attachParts, mc.mrkdwnToMatrixHtml(ctx, attachment.Text, mentions))
	} else if attachment.Fallback != "" {
		attachParts = append(attachParts, mc.mrkdwnToMatrixHtml(ctx, attachment.Fallback, mentions))
	}
	return strings.Join(attachParts, "<br>")
}

func (mc *MessageConverter) renderMessageUnfurlFallback(ctx context.Context, attachment slack.Attachment, mentions *event.Mentions) string {
	var htmlText strings.Builder
	var authorMXID id.UserID
	authorName := attachment.AuthorName
	if attachment.AuthorID != "" && ctx.Value(contextKeySource) != nil {
		if mxid, ghostName := mc.GetMentionedUserInfo(ctx, attachment.AuthorID); ghostName != "" {
			authorMXID = mxid
			authorName = ghostName
		}
	}
	if authorName == "" {
		authorName = attachment.Title
	}
	if authorName != "" {
		authorName = html.EscapeString(authorName)
		if authorMXID != "" {
			_, _ = fmt.Fprintf(&htmlText, `<b><a href="%s">%s</a></b><br>`, authorMXID.URI().MatrixToURL(), authorName)
		} else {
			_, _ = fmt.Fprintf(&htmlText, `<b>%s</b><br>`, authorName)
		}
	}
	if attachment.Text != "" {
		htmlText.WriteString(mc.mrkdwnToMatrixHtml(ctx, attachment.Text, mentions))
	} else if attachment.Fallback != "" {
		htmlText.WriteString(mc.mrkdwnToMatrixHtml(ctx, attachment.Fallback, mentions))
	}
	return htmlText.String()
}

// slackAttachmentColors are the hex values Slack uses for the named attachment colors.
var slackAttachmentColors = map[string]string{
	"good":    "#2eb886",
	"warning": "#daa038",
	"danger":  "#a30200",
}

var hexColorRegex = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// normalizeAttachmentColor converts the color of a legacy attachment (the bar Slack draws on its left side)
// into a lowercase #rrggbb string. Unset and unrecognized values return an empty string.
func normalizeAttachmentColor(color string) string {
	if hex, ok := slackAttachmentColors[color]; ok {
		return hex
	} else if !hexColorRegex.MatchString(color) {
		return ""
	}
	color = strings.ToLower(color)
	if len(color) == 4 {
		color = string([]byte{'#', color[1], color[1], color[2], color[2], color[3], color[3]})
	}
	return color
}

func attachmentBlockquoteTag(color string) string {
	if color == "" {
		return "<blockquote>"
	}
	return fmt.Sprintf(`<blockquote data-mx-border-color="%s">`, color)
}

func isGiphyBlocks(blocks slack.Blocks) bool {
	return len(blocks.BlockSet) == 2 &&
		blocks.BlockSet[0].BlockType() == slack.MBTImage &&
		blocks.BlockSet[1].BlockType() == slack.MBTContext
}

func isImageBlockWithURL(block slack.Block) bool {
	imageBlock, ok := block.(*slack.ImageBlock)
	return ok && imageBlock.ImageURL != ""
}

func (mc *MessageConverter) slackBlocksToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, blocks slack.Blocks, attachments []slack.Attachment) (*bridgev2.ConvertedMessagePart, error) {
	// Special case for bots like the Giphy bot which send images in a specific format
	if isGiphyBlocks(blocks) {
		imageBlock := blocks.BlockSet[0].(*slack.ImageBlock)
		return mc.renderImageBlock(ctx, portal, intent, imageBlock.ImageURL)
	}
	blocks.BlockSet = slices.DeleteFunc(slices.Clone(blocks.BlockSet), isImageBlockWithURL)
	if len(blocks.BlockSet) == 0 && len(attachments) == 0 {
		return nil, nil
	}

	tables := &renderedTables{}
	ctx = context.WithValue(ctx, contextKeyTables, tables)
	mentions := &event.Mentions{}
	urlPreviews := make([]*event.BeeperLinkPreview, 0)
	var htmlText strings.Builder
	var attachmentColors []string
	hasAttachmentColor := false

	htmlText.WriteString(mc.blocksToHTML(ctx, blocks, false, mentions))

	if len(attachments) > 0 && htmlText.String() != "" {
		htmlText.WriteString("<br>")
	}

	for _, attachment := range attachments {
		if isImageAttachment(&attachment) {
			continue
		}
		color := normalizeAttachmentColor(attachment.Color)
		blockquoteTag := attachmentBlockquoteTag(color)
		startLen := htmlText.Len()
		if attachment.IsMsgUnfurl {
			for _, message_block := range attachment.MessageBlocks {
				renderedAttachment := mc.blocksToHTML(ctx, message_block.Message.Blocks, true, mentions)
				htmlText.WriteString(fmt.Sprintf("%s<b>%s</b><br>%s<a href=\"%s\"><i>%s</i></a><br></blockquote>",
					blockquoteTag, html.EscapeString(attachment.AuthorName), renderedAttachment, html.EscapeString(attachment.FromURL), html.EscapeString(attachment.Footer)))
			}
			if htmlText.Len() == startLen {
				if fallback := mc.renderMessageUnfurlFallback(ctx, attachment, mentions); fallback != "" {
					htmlText.WriteString(fmt.Sprintf("%s%s</blockquote>", blockquoteTag, fallback))
				}
			}
		} else if attachment.FromURL != "" && attachment.OriginalURL != "" && (attachment.Title != "" || attachment.ImageURL == attachment.FromURL) && (len(attachment.Fields) == 0 || !attachment.IsAppUnfurl) && len(attachment.Actions) == 0 {
			urlPreviews = append(urlPreviews, mc.attachmentToURLPreview(ctx, portal, intent, attachment))
			continue
		} else if len(attachment.Blocks.BlockSet) > 0 {
			for _, message_block := range attachment.Blocks.BlockSet {
				renderedAttachment, _ := mc.renderSlackBlock(ctx, message_block, mentions)
				htmlText.WriteString(fmt.Sprintf("%s%s</blockquote>", blockquoteTag, renderedAttachment))
			}
		} else {
			if len(attachment.Pretext) > 0 {
				htmlText.WriteString(fmt.Sprintf("<p>%s</p>", mc.mrkdwnToMatrixHtml(ctx, attachment.Pretext, mentions)))
			}
			htmlText.WriteString(fmt.Sprintf("%s%s", blockquoteTag, mc.renderAttachmentFallback(ctx, attachment, mentions)))
			if len(attachment.Fields) > 0 {
				var fieldBody string
				var short = false
				for _, field := range attachment.Fields {
					if !short {
						fieldBody += "<tr>"
					}
					fieldBody += fmt.Sprintf("<td><strong>%s</strong><br>%s</td>",
						html.EscapeString(field.Title), mc.mrkdwnToMatrixHtml(ctx, field.Value, mentions))
					short = !short && field.Short
					if !short {
						fieldBody += "</tr>"
					}
				}
				htmlText.WriteString(fmt.Sprintf("<table>%s</table>", fieldBody))
			} else {
				htmlText.WriteString("<br>")
			}
			var footerParts []string
			if len(attachment.Footer) > 0 {
				footerParts = append(footerParts, mc.mrkdwnToMatrixHtml(ctx, attachment.Footer, mentions))
			}
			if len(attachment.Ts) > 0 {
				ts, _ := attachment.Ts.Int64()
				t := time.Unix(ts, 0)
				footerParts = append(footerParts, t.Local().Format("Jan 02, 2006 15:04:05 MST"))
			}
			if len(footerParts) > 0 {
				htmlText.WriteString(fmt.Sprintf("<sup>%s</sup>", strings.Join(footerParts, " | ")))
			}
			htmlText.WriteString("</blockquote>")
		}
		if htmlText.Len() > startLen {
			attachmentColors = append(attachmentColors, color)
			hasAttachmentColor = hasAttachmentColor || color != ""
		}
	}

	content := format.HTMLToContent(htmlText.String())
	tables.withTableBody(&content, htmlText.String())
	content.Mentions = mentions
	content.BeeperLinkPreviews = urlPreviews
	part := &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: &content,
	}
	if hasAttachmentColor {
		// One entry per attachment rendered as a quote, in order, with an empty string for attachments without a color.
		part.Extra = map[string]any{"fi.mau.slack.attachment_colors": attachmentColors}
	}
	return part, nil
}
