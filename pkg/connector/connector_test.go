package connector

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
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
		{"chat.recommended", `{"action":"recommened.user","title":"An","description":"{\"phone\":\"0900000001\"}"}`, "m.text", "👤 Contact: An\n0900000001"},
		{"chat.ecard", `{"title":"","description":"Hai bạn đã kết bạn"}`, "m.notice", "Hai bạn đã kết bạn"},
		{"phone.35", `{"title":"Đổi hình nền"}`, "m.notice", "Đổi hình nền"},
		{"phone.15", `{"title":"Cảnh báo","description":"Đăng nhập mới","href":"https://example.com/x"}`, "m.notice", "Cảnh báo\nĐăng nhập mới\nhttps://example.com/x"},
		{"phone.24", `{"params":"{\"customMsg\":{\"msg\":{\"vi\":\"Thẻ ngân hàng\"}}}"}`, "m.notice", "Thẻ ngân hàng"},
		{"chat.recommended", `{"action":"recommened.calltime","params":"{\"duration\":65,\"calltype\":0}"}`, "m.notice", "📞 Voice call (1:05)"},
		{"chat.recommended", `{"action":"recommened.misscall","params":"{\"calltype\":1}"}`, "m.notice", "📞 Missed video call"},
		{"webchat", `{"title":"An đã ghim tin nhắn Chào.","action":"msginfo.actionlist","params":"{\"msg\":{\"vi\":\"%1$s đã ghim tin nhắn %2$s.\"}}"}`, "m.notice", "An đã ghim tin nhắn Chào."},
		{"webchat", `{"action":"msginfo.actionlist"}`, "m.notice", "Unsupported message (webchat), see it in Zalo"},
		{"phone.99", `{}`, "m.notice", "Unsupported message (phone.99), see it in Zalo"},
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

func TestShapes(t *testing.T) {
	message := func(id, sender model.ID, kind string, content model.Content) api.SyncedMessage {
		return api.SyncedMessage{Message: model.Message{Data: model.MessageData{MsgID: id, UIDFrom: sender, MsgType: kind, Content: content}}}
	}
	list := []api.SyncedMessage{
		message("1", "9991", "webchat", model.Content{Text: "secret"}),
		message("2", "9991", "webchat", model.Content{Text: "secret"}),
		message("", "9991", "webchat", model.Content{Text: "secret"}),
		message("3", "", "phone.35", model.Content{}),
		message("4", "9991", "chat.photo", model.Content{Object: json.RawMessage(`{"title":"secret","href":"https://secret","params":"{\"hd\":\"secret\"}"}`)}),
	}
	want := map[string]int{
		"chat without id": 1, "webchat": 2, "webchat no-id": 1, "phone.35 empty no-sender": 1, "chat.photo object  params(hd) href": 1,
	}
	if got := shapes([]api.SyncedConversation{{Messages: list}}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
	list = append(list, message("", "9991", "webchat", model.Content{Text: "x"}), api.SyncedMessage{Recalled: true, Message: list[0].Message})
	list[5].Data.CliMsgID = "77"
	if got := syncedMessages(list); len(got) != 4 || got[2].Data.MsgID != "4" || messageID("", got[3].Data.CliMsgID) != "c77" {
		t.Errorf("usable: %v", got)
	}
}

func TestSignalFields(t *testing.T) {
	got := signalFields(model.JSONText(`{"syncId":"secret","idx":3,"isLast":"1","msgUrl":"https://secret","scopes":[{"a":1}],"status":4,"x":5}`))
	if want := "idx=3 isLast=\"1\" msgUrl=text scopes=list status=4 syncId=text x=value"; strings.Join(got, " ") != want {
		t.Errorf("got %v", got)
	}
	if got := signalFields(nil); len(got) != 1 {
		t.Errorf("got %v", got)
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
