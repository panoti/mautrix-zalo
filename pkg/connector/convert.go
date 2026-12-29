package connector

import (
	"cmp"
	"context"
	"html"
	"strings"

	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func messageMetadata(m *model.Message) *MessageMetadata {
	meta := &MessageMetadata{
		CliMsgID: string(m.Data.CliMsgID), MsgType: m.Data.MsgType, TS: string(m.Data.TS), TTL: int(m.Data.TTL),
	}
	if _, isText := msgconv.ReadText(m.Data); !isText {
		meta.Content = m.Data.Content.Object
	}
	return meta
}

func (c *ZaloClient) convertMessage(ctx context.Context, _ *bridgev2.Portal, _ bridgev2.MatrixAPI, m *model.Message) (*bridgev2.ConvertedMessage, error) {
	return c.convert(ctx, m, nil), nil
}

// convert turns a message into Matrix's form. together are the ids of the messages that are posted along with it.
func (c *ZaloClient) convert(ctx context.Context, m *model.Message, together map[model.ID]bool) *bridgev2.ConvertedMessage {
	var content *event.MessageEventContent
	if text, ok := msgconv.ReadText(m.Data); ok && (text.Text != "" || m.Data.MsgType == "webchat") {
		content = msgconv.ToMatrix(text, c.matrixID)
	} else {
		content = describe(m.Data)
	}
	converted := &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
		Type: event.EventMessage, Content: content, DBMetadata: messageMetadata(m),
	}}}
	quote := m.Data.Quote
	if quote == nil || quote.GlobalMsgID == "" || quote.GlobalMsgID == "0" {
		return converted
	}
	target := networkid.MessageID(quote.GlobalMsgID)
	known := together[quote.GlobalMsgID]
	if !known {
		found, err := c.connector.Bridge.DB.Message.GetFirstPartByID(ctx, c.login.ID, target)
		known = err == nil && found != nil
	}
	if known {
		converted.ReplyTo = &networkid.MessageOptionalPartID{MessageID: target}
	} else {
		msgconv.AddQuote(content, cmp.Or(quote.FromD, string(quote.OwnerID)), cmp.Or(quote.Msg, "📎"))
	}
	return converted
}

// matrixID returns the owner's own Matrix ID for the owner, and the one that stands for them for everyone else.
func (c *ZaloClient) matrixID(uid model.ID) id.UserID {
	if uid == c.ownID() {
		return c.login.UserMXID
	}
	if !isNumber(string(uid)) {
		return ""
	}
	return c.connector.Bridge.Matrix.FormatGhostMXID(networkid.UserID(uid))
}

var labels = map[string]string{
	"chat.photo":        "📷 Photo",
	"chat.doodle":       "🎨 Drawing",
	"chat.gif":          "🎞️ GIF",
	"chat.sticker":      "😀 Sticker",
	"chat.voice":        "🎤 Voice message",
	"chat.video.msg":    "🎬 Video",
	"share.file":        "📄 File",
	"chat.location.new": "📍 Location",
	"chat.todo":         "☑️ Reminder",
	"group.poll":        "📊 Poll",
}

// describe stands in for a message that is not a text. Media are not carried over yet, so it links to them.
func describe(data model.MessageData) *event.MessageEventContent {
	attachment, _ := data.Content.Attachment()
	result := &event.MessageEventContent{MsgType: event.MsgText, Mentions: &event.Mentions{}}
	label := labels[data.MsgType]
	switch {
	case data.MsgType == "chat.recommended" && attachment.Action == "recommened.user":
		label = "👤 Contact"
	case data.MsgType == "chat.link", data.MsgType == "chat.recommended":
		// A link that someone typed: the title is their text, often with the link in it.
		result.Body = strings.TrimSpace(attachment.Title)
		if attachment.Href != "" && !strings.Contains(result.Body, attachment.Href) {
			result.Body = strings.TrimSpace(result.Body + "\n" + attachment.Href)
		}
		if result.Body != "" {
			return result
		}
		label = "🔗 Link"
	case data.MsgType == "chat.ecard":
		// Zalo itself says something, for example that two people are friends now.
		result.MsgType = event.MsgNotice
		result.Body = cmp.Or(strings.TrimSpace(attachment.Title), strings.TrimSpace(attachment.Description), "Zalo card")
		return result
	}
	if label == "" {
		result.MsgType = event.MsgNotice
		// The phone keeps notices of Zalo as messages of many kinds. They say what they are about.
		if notice := cmp.Or(strings.TrimSpace(attachment.Title), strings.TrimSpace(attachment.Description)); notice != "" &&
			strings.HasPrefix(data.MsgType, "phone.") {
			result.Body = notice
			return result
		}
		result.Body = "Unsupported message (" + data.MsgType + "), see it in Zalo"
		return result
	}
	caption := cmp.Or(strings.TrimSpace(attachment.Title), strings.TrimSpace(attachment.Description))
	result.Body = label
	formatted := html.EscapeString(label)
	if strings.HasPrefix(attachment.Href, "https://") {
		result.Body += ": " + attachment.Href
		formatted = `<a href="` + html.EscapeString(attachment.Href) + `">` + formatted + "</a>"
	}
	if caption != "" && caption != attachment.Href {
		result.Body += "\n" + caption
		formatted += "<br>" + strings.ReplaceAll(html.EscapeString(caption), "\n", "<br>")
	}
	result.Format, result.FormattedBody = event.FormatHTML, formatted
	return result
}
