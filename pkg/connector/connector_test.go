package connector

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

func TestSession(t *testing.T) {
	seal, err := newSeal(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	want := zca.Credentials{IMEI: "made-up", UserAgent: "test"}
	sealed, err := sealSession(seal, want)
	if err != nil || strings.Contains(string(sealed), "made-up") {
		t.Fatalf("not encrypted: %v", err)
	}
	if got, err := openSession(seal, sealed); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	other, _ := newSeal(strings.Repeat("cd", 32))
	if _, err := openSession(other, sealed); err == nil {
		t.Error("opened with another key")
	}
	if _, err := openSession(seal, nil); err == nil {
		t.Error("opened nothing")
	}
	for _, key := range []string{"", "abcd", strings.Repeat("xy", 32)} {
		if _, err := newSeal(key); err == nil {
			t.Errorf("key %q was accepted", key)
		}
	}
}

func TestIDs(t *testing.T) {
	for id, want := range map[networkid.PortalID]struct {
		kind model.ThreadType
		chat model.ID
		ok   bool
	}{
		"u:9991": {model.ThreadUser, "9991", true}, "g:9992": {model.ThreadGroup, "9992", true},
		"9991": {}, "u:": {}, "u:99a": {}, "x:9991": {},
	} {
		kind, chat, ok := parsePortalID(id)
		if kind != want.kind || chat != want.chat || ok != want.ok {
			t.Errorf("%s: %v %v %v", id, kind, chat, ok)
		}
		if ok && portalID(kind, chat) != id {
			t.Errorf("%s doesn't come back", id)
		}
	}
	if !newer("10", "9") || newer("9", "10") || newer("9", "9") || !newer("1", "") {
		t.Error("newer is wrong")
	}
}

func TestDescribe(t *testing.T) {
	for _, test := range []struct{ kind, content, msgType, body string }{
		{"chat.photo", `{"href":"https://example.com/a.jpg","title":"đẹp"}`, "m.text", "📷 Photo: https://example.com/a.jpg\nđẹp"},
		{"chat.voice", `{"href":"javascript:x"}`, "m.text", "🎤 Voice message"},
		{"chat.recommended", `{"action":"recommened.link","title":"xem https://example.com","href":"https://example.com"}`, "m.text", "xem https://example.com"},
		{"chat.link", `{"title":"xem","href":"https://example.com"}`, "m.text", "xem\nhttps://example.com"},
		{"chat.recommended", `{"action":"recommened.user","title":"An"}`, "m.text", "👤 Contact\nAn"},
		{"chat.ecard", `{"title":"","description":"Hai bạn đã kết bạn"}`, "m.notice", "Hai bạn đã kết bạn"},
		{"chat.new", `{}`, "m.notice", "Unsupported message (chat.new), see it in Zalo"},
	} {
		got := describe(model.MessageData{MsgType: test.kind, Content: model.Content{Object: json.RawMessage(test.content)}})
		if string(got.MsgType) != test.msgType || got.Body != test.body {
			t.Errorf("%s: %s %q", test.kind, got.MsgType, got.Body)
		}
		if got.Format == event.FormatHTML && strings.Contains(got.FormattedBody, "javascript") {
			t.Errorf("%s: unsafe link", test.kind)
		}
	}
}

func TestMetadata(t *testing.T) {
	text := &model.Message{Data: model.MessageData{CliMsgID: "1", MsgType: "webchat", TS: "2", Content: model.Content{Text: "secret"}}}
	styled := &model.Message{Data: model.MessageData{MsgType: "webchat", Content: model.Content{Object: json.RawMessage(`{"title":"secret","action":"rtf"}`)}}}
	photo := &model.Message{Data: model.MessageData{MsgType: "chat.photo", Content: model.Content{Object: json.RawMessage(`{"href":"x"}`)}}}
	for _, m := range []*model.Message{text, styled} {
		if data, _ := json.Marshal(messageMetadata(m)); strings.Contains(string(data), "secret") {
			t.Errorf("the text of a message is kept in the database: %s", data)
		}
	}
	if len(messageMetadata(photo).Content) == 0 {
		t.Error("a photo can't be replied to without its content")
	}
}

func TestRecalled(t *testing.T) {
	var meta UserLoginMetadata
	for i := range maxRecalled + 10 {
		meta.addRecalled(model.ID(strconv.Itoa(i)))
		meta.addRecalled(model.ID(strconv.Itoa(i)))
	}
	if n := len(meta.Recalled); n != maxRecalled || meta.Recalled[0] != "10" || meta.Recalled[n-1] != "509" {
		t.Errorf("%d recalled messages are kept: %v", n, meta.Recalled)
	}
}

func TestPick(t *testing.T) {
	all := []match{{"u:9991", "Đường An"}, {"u:9992", "An"}, {"g:9993", "Nhóm An Bình"}, {"g:9994", "Cà phê"}}
	for query, want := range map[string]string{
		"duong": "u:9991", "AN": "u:9992", "g:9994": "g:9994", "ca phe ": "g:9994", "nobody": "", "n": "u:9992 u:9991 g:9993",
	} {
		var got []string
		for _, m := range pick(all, query) {
			got = append(got, string(m.id))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: got %v, want %s", query, got, want)
		}
	}
}

func TestAvatar(t *testing.T) {
	a := avatar("https://example.com/a.jpg?x=1")
	b := avatar("https://example.com/a.jpg?x=2")
	if a == nil || b == nil || a.ID != b.ID {
		t.Error("the same picture has two ids")
	}
	for _, address := range []string{"", "http://example.com/a.jpg", "file:///etc/passwd"} {
		if avatar(address) != nil {
			t.Errorf("%q was accepted", address)
		}
	}
}
