package msgconv

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func user(uid model.ID) id.UserID {
	if uid == "9990" {
		return ""
	}
	return id.UserID("@zalo_" + string(uid) + ":example.com")
}

func TestReadText(t *testing.T) {
	var data model.MessageData
	err := json.Unmarshal([]byte(`{"msgType":"webchat","content":{"title":"xin chào","action":"rtf",
		"params":"{\"styles\":[{\"start\":4,\"len\":4,\"st\":\"b\"}],\"ver\":0}"},
		"mentions":[{"uid":"-1","pos":0,"len":3,"type":1}]}`), &data)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := ReadText(data)
	want := Text{Text: "xin chào", Styles: []model.Style{{Start: 4, Len: 4, St: "b"}}, Mentions: []model.Mention{{Pos: 0, UID: "-1", Len: 3}}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, ok)
	}
	data = model.MessageData{MsgType: "chat.photo", Content: model.Content{Object: json.RawMessage(`{"title":"","href":"https://example.com/a.jpg"}`)}}
	if _, ok := ReadText(data); ok {
		t.Error("a photo is not a text")
	}
}

func TestToMatrix(t *testing.T) {
	for _, test := range []struct {
		name string
		text Text
		html string
	}{
		{"plain", Text{Text: "a < b\nc"}, ""},
		{"unknown style", Text{Text: "abc", Styles: []model.Style{{Start: 0, Len: 3, St: "c_db342e"}}}, ""},
		{"bold after an emoji", Text{Text: "😀 đậm <", Styles: []model.Style{{Start: 3, Len: 3, St: "b"}}}, "😀 <strong>đậm</strong> &lt;"},
		{"crossing styles", Text{Text: "abcdef", Styles: []model.Style{{Start: 0, Len: 4, St: "b"}, {Start: 2, Len: 4, St: "i"}}},
			"<strong>ab</strong><strong><em>cd</em></strong><em>ef</em>"},
		{"line break", Text{Text: "a\nb", Styles: []model.Style{{Start: 0, Len: 3, St: "u"}}}, "<u>a<br>b</u>"},
		{"too long", Text{Text: "abc", Styles: []model.Style{{Start: 1, Len: 99, St: "s"}}}, "a<del>bc</del>"},
		{"outside", Text{Text: "abc", Styles: []model.Style{{Start: 7, Len: 2, St: "s"}, {Start: -1, Len: 2, St: "s"}}}, ""},
		{"mention with a style inside", Text{Text: "@An ơi", Styles: []model.Style{{Start: 1, Len: 2, St: "b"}},
			Mentions: []model.Mention{{Pos: 0, UID: "9991", Len: 3}}},
			`<a href="https://matrix.to/#/@zalo_9991:example.com">@<strong>An</strong></a> ơi`},
		{"mention of a stranger", Text{Text: "@An", Mentions: []model.Mention{{Pos: 0, UID: "9990", Len: 3}}}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := ToMatrix(test.text, user)
			if got.FormattedBody != test.html || got.Body != test.text.Text || (got.Format != "") != (test.html != "") {
				t.Errorf("got %q (%s)", got.FormattedBody, got.Format)
			}
		})
	}
	got := ToMatrix(Text{Text: "@All @An", Mentions: []model.Mention{{Pos: 0, UID: "-1", Len: 4}, {Pos: 5, UID: "9991", Len: 3}}}, user)
	if !got.Mentions.Room || len(got.Mentions.UserIDs) != 1 {
		t.Errorf("mentions: %+v", got.Mentions)
	}
}

func TestToZalo(t *testing.T) {
	person := func(user id.UserID) (model.ID, string, bool) {
		if user == "@zalo_9991:example.com" {
			return "9991", "An 😀", true
		}
		return "", "", false
	}
	for _, test := range []struct {
		name, html string
		want       Text
	}{
		{"plain", "", Text{Text: "body"}},
		{"nothing in it", "<p></p>", Text{Text: "body"}},
		{"styles", "a <strong>b <em>c</em></strong> <u>d</u> <del>e</del>", Text{Text: "a b c d e", Styles: []model.Style{
			{Start: 4, Len: 1, St: "i"}, {Start: 2, Len: 3, St: "b"}, {Start: 6, Len: 1, St: "u"}, {Start: 8, Len: 1, St: "s"}}}},
		{"line breaks", "a<br/>\nb<br><br>c", Text{Text: "a\nb\n\nc"}},
		{"paragraphs", "<p>a</p>\n<p>b\nc</p>\n", Text{Text: "a\n\nb c"}},
		{"style after a line break", "a<br><b>b</b>", Text{Text: "a\nb", Styles: []model.Style{{Start: 2, Len: 1, St: "b"}}}},
		{"heading", "<h1>T</h1><p>x</p>", Text{Text: "T\n\nx", Styles: []model.Style{{Start: 0, Len: 1, St: "b"}}}},
		{"lists", "<p>x</p><ul>\n<li>a</li>\n<li><p>b</p></li></ul><ol start=\"3\"><li>c<ul><li>d</li></ul></li><li>e</li></ol>",
			Text{Text: "x\n\n• a\n• b\n3. c\n  • d\n4. e"}},
		{"code", "<pre><code>if x {\n  y\n\n}\n</code></pre>", Text{Text: "if x {\n  y\n\n}"}},
		{"quote", "<blockquote><p>a<br>b</p></blockquote><p>c</p>", Text{Text: "> a\n> b\n\nc"}},
		{"links", `<a href="https://example.com/">example.com</a> <a href="https://example.com/x">here</a>`,
			Text{Text: "example.com here (https://example.com/x)"}},
		{"same link", `<a href="https://example.com/x">https://example.com/x</a>`, Text{Text: "https://example.com/x"}},
		{"mention", `<a href="https://matrix.to/#/@zalo_9991:example.com">An</a>: hi`,
			Text{Text: "@An 😀: hi", Mentions: []model.Mention{{Pos: 0, UID: "9991", Len: 6}}}},
		{"mention of a stranger", `<a href="https://matrix.to/#/@bob:example.com">Bob</a> hi`, Text{Text: "Bob hi"}},
		{"reply fallback", "<mx-reply><blockquote>old</blockquote></mx-reply>new", Text{Text: "new"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := &event.MessageEventContent{MsgType: event.MsgText, Body: "body"}
			if test.html != "" {
				content.Format, content.FormattedBody = event.FormatHTML, test.html
			}
			if got := ToZalo(content, person); !reflect.DeepEqual(got, test.want) {
				t.Errorf("got  %+v\nwant %+v", got, test.want)
			}
		})
	}
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: "chào @room nhé", Mentions: &event.Mentions{Room: true}}
	want := Text{Text: "chào @All nhé", Mentions: []model.Mention{{Pos: 5, UID: "-1", Len: 4}}}
	if got := ToZalo(content, person); !reflect.DeepEqual(got, want) {
		t.Errorf("everyone: got %+v", got)
	}
}
