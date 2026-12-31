package connector

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strings"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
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

func (c *ZaloClient) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, m *model.Message) (*bridgev2.ConvertedMessage, error) {
	return c.convert(ctx, room{intent, portal.MXID}, m, nil), nil
}

// convert turns a message into Matrix's form. together are the ids of the messages that are posted along with it.
func (c *ZaloClient) convert(ctx context.Context, to room, m *model.Message, together map[networkid.MessageID]bool) *bridgev2.ConvertedMessage {
	var content *event.MessageEventContent
	kind := event.EventMessage
	if text, ok := msgconv.ReadText(m.Data); ok && (text.Text != "" || m.Data.MsgType == "webchat") {
		content = msgconv.ToMatrix(text, c.matrixID)
	} else {
		var err error
		if content, kind, err = c.carry(ctx, to, m.Data); err != nil {
			c.login.Log.Err(err).Str("message_id", string(m.Data.MsgID)).Str("message_type", m.Data.MsgType).
				Msg("Failed to copy a file, linking to it instead")
			content = nil
		}
		if content == nil {
			content, kind = describe(m.Data), event.EventMessage
		}
	}
	converted := &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
		Type: kind, Content: content, DBMetadata: messageMetadata(m),
	}}}
	if m.Data.TTL > 0 {
		converted.Disappear = database.DisappearingSetting{
			Type: event.DisappearingTypeAfterSend, Timer: time.Duration(m.Data.TTL) * time.Millisecond,
			DisappearAt: m.Data.TS.Time().Add(time.Duration(m.Data.TTL) * time.Millisecond),
		}
	}
	quote := m.Data.Quote
	if quote == nil || messageID(quote.GlobalMsgID, quote.CliMsgID) == "" {
		return converted
	}
	var target networkid.MessageID
	if id := messageID(quote.GlobalMsgID, ""); together[id] {
		target = id
	} else if id := messageID("", quote.CliMsgID); together[id] {
		target = id
	} else {
		target = c.knownMessage(ctx, quote.GlobalMsgID, quote.CliMsgID)
	}
	if target != "" {
		converted.ReplyTo = &networkid.MessageOptionalPartID{MessageID: target}
	} else if content.MsgType == event.MsgText {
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

// describe stands in for a message that is neither a text nor a file, and for a file that couldn't be copied.
func describe(data model.MessageData) *event.MessageEventContent {
	attachment, _ := data.Content.Attachment()
	result := &event.MessageEventContent{MsgType: event.MsgText, Mentions: &event.Mentions{}}
	label := labels[data.MsgType]
	switch {
	case data.MsgType == "chat.recommended" && attachment.Action == "recommened.user":
		return describeContact(attachment)
	case data.MsgType == "chat.recommended" && slices.Contains(callActions, attachment.Action):
		result.MsgType, result.Body = event.MsgNotice, describeCall(attachment)
		return result
	case data.MsgType == "chat.link", data.MsgType == "chat.recommended":
		// A link that someone typed: the title is their text, often with the link in it.
		result.Body = strings.TrimSpace(msgconv.WithEmoji(attachment.Title))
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
		// The phone keeps notices of Zalo as messages of many kinds, and live ones, such as who pinned a message, come as
		// a text that isn't one. They say what they are about.
		isNotice := data.MsgType == "webchat" || strings.HasPrefix(data.MsgType, "phone.")
		if notice := noticeText(data, attachment); notice != "" && isNotice {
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

func describeContact(attachment model.AttachmentContent) *event.MessageEventContent {
	lines := []string{"👤 Contact"}
	if name := strings.TrimSpace(attachment.Title); name != "" {
		lines[0] += ": " + name
	}
	for _, source := range []string{attachment.Description, attachment.Params} {
		var card struct {
			Phone model.ID `json:"phone"`
		}
		if json.Unmarshal([]byte(source), &card) == nil && card.Phone != "" {
			lines = append(lines, string(card.Phone))
			break
		}
	}
	return &event.MessageEventContent{MsgType: event.MsgText, Body: strings.Join(lines, "\n"), Mentions: &event.Mentions{}}
}

var callActions = []string{"recommened.calltime", "recommened.misscall", "recommened.calling", "recommened.receivecall"}

func describeCall(attachment model.AttachmentContent) string {
	var call struct {
		Duration model.Int `json:"duration"`
		CallType model.Int `json:"calltype"`
	}
	_ = json.Unmarshal([]byte(attachment.Params), &call)
	kind := "voice call"
	if call.CallType == 1 {
		kind = "video call"
	}
	if attachment.Action == "recommened.misscall" {
		return "📞 Missed " + kind
	}
	text := "📞 " + strings.ToUpper(kind[:1]) + kind[1:]
	if call.Duration > 0 {
		text += fmt.Sprintf(" (%d:%02d)", call.Duration/60, call.Duration%60)
	}
	return text
}

// noticeText is what a card or a notice says, with its link.
func noticeText(data model.MessageData, attachment model.AttachmentContent) string {
	var card struct {
		CustomMsg struct {
			Msg struct{ VI, EN string } `json:"msg"`
		} `json:"customMsg"`
	}
	_ = json.Unmarshal([]byte(attachment.Params), &card)
	var lines []string
	for _, line := range []string{attachment.Title, attachment.Description, data.Content.Text} {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "{") && !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		if line := strings.TrimSpace(cmp.Or(card.CustomMsg.Msg.VI, card.CustomMsg.Msg.EN)); line != "" {
			lines = append(lines, line)
		}
	}
	if strings.HasPrefix(attachment.Href, "https://") {
		lines = append(lines, attachment.Href)
	}
	return strings.Join(lines, "\n")
}
