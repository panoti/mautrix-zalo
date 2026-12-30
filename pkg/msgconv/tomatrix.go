// Package msgconv turns Zalo's texts into Matrix's and back. It makes no requests.
package msgconv

import (
	"encoding/json"
	"html"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Text is a text with its styles and the people it names. Positions are counted in UTF-16, as Zalo does.
type Text struct {
	Text     string
	Styles   []model.Style
	Mentions []model.Mention
}

// ReadText returns the text of a message. ok is false if it is something else: a photo, a file...
func ReadText(data model.MessageData) (text Text, ok bool) {
	text.Text = data.Content.Text
	if !data.Content.IsText() {
		content, isAttachment := data.Content.Attachment()
		if !isAttachment || content.Action != "rtf" {
			return Text{}, false
		}
		text.Text = content.Title
		var params struct {
			Styles []model.Style `json:"styles"`
		}
		if json.Unmarshal([]byte(content.Params), &params) == nil {
			text.Styles = params.Styles
		}
	}
	for _, m := range data.Mentions {
		uid := m.UID
		if m.Type == 1 {
			uid = model.MentionAll
		}
		text.Mentions = append(text.Mentions, model.Mention{Pos: int(m.Pos), UID: uid, Len: int(m.Len)})
	}
	return text, true
}

var tags = map[model.TextStyle]string{
	model.StyleBold: "strong", model.StyleItalic: "em", model.StyleUnderline: "u", model.StyleStrikeThrough: "del",
	model.StyleBig: "strong",
}

// ToMatrix converts a text, and Zalo's codes in it to emoji. userID gives the Matrix ID of a person, or nothing if there is none.
func ToMatrix(text Text, userID func(model.ID) id.UserID) *event.MessageEventContent {
	text = replaceCodes(text)
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: text.Text, Mentions: &event.Mentions{}}
	units := utf16.Encode([]rune(text.Text))
	type span struct {
		start, end  int
		open, close string
	}
	var spans []span
	add := func(start, length int, open, close string) {
		end := min(start+length, len(units))
		if start >= 0 && start < end {
			spans = append(spans, span{start, end, open, close})
		}
	}
	// Mentions come first, so that styles are inside the link and never cut it in two.
	for _, m := range text.Mentions {
		if m.UID == model.MentionAll {
			content.Mentions.Room = true
			continue
		}
		user := userID(m.UID)
		if user == "" || m.Pos < 0 || m.Len <= 0 || m.Pos >= len(units) {
			continue
		}
		add(m.Pos, m.Len, `<a href="`+html.EscapeString(user.URI().MatrixToURL())+`">`, "</a>")
		if !slices.Contains(content.Mentions.UserIDs, user) {
			content.Mentions.UserIDs = append(content.Mentions.UserIDs, user)
		}
	}
	links := len(spans)
	for _, s := range text.Styles {
		if tag := tags[s.St]; tag != "" {
			add(s.Start, s.Len, "<"+tag+">", "</"+tag+">")
		}
	}
	if len(spans) == 0 {
		return content
	}
	cuts := []int{0, len(units)}
	for _, s := range spans {
		cuts = append(cuts, s.start, s.end)
	}
	slices.Sort(cuts)
	cuts = slices.Compact(cuts)
	var out strings.Builder
	for i := 1; i < len(cuts); i++ {
		start, end := cuts[i-1], cuts[i]
		var open []span
		for n, s := range spans {
			if s.start > start || s.end < end {
				continue
			}
			if n >= links {
				if !slices.ContainsFunc(open, func(o span) bool { return o.open == s.open }) {
					open = append(open, s)
				}
				continue
			}
			if s.start == start {
				out.WriteString(s.open)
			}
		}
		for _, s := range open {
			out.WriteString(s.open)
		}
		part := html.EscapeString(string(utf16.Decode(units[start:end])))
		out.WriteString(strings.ReplaceAll(part, "\n", "<br>"))
		for _, s := range slices.Backward(open) {
			out.WriteString(s.close)
		}
		for _, s := range spans[:links] {
			if s.end == end {
				out.WriteString(s.close)
			}
		}
	}
	content.Format, content.FormattedBody = event.FormatHTML, out.String()
	return content
}

// AddQuote puts a quoted text in front, for a reply to a message that has no copy in Matrix.
func AddQuote(content *event.MessageEventContent, name, quoted string) {
	if quoted == "" {
		return
	}
	quoted = WithEmoji(quoted)
	content.EnsureHasHTML()
	content.FormattedBody = "<blockquote><strong>" + html.EscapeString(name) + "</strong><br>" +
		strings.ReplaceAll(html.EscapeString(quoted), "\n", "<br>") + "</blockquote>" + content.FormattedBody
	content.Body = "> " + name + ": " + strings.ReplaceAll(quoted, "\n", "\n> ") + "\n\n" + content.Body
}
