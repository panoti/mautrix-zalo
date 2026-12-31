package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"
)

func TestReadPinnedChats(t *testing.T) {
	got := readPinnedChats([]string{"u9991", "g9999", "9992", "u", "", "x9993", "uabc"})
	if len(got) != 2 || !got["u:9991"] || !got["g:9999"] {
		t.Errorf("got %v", got)
	}
}

func TestWithPinned(t *testing.T) {
	chats := []api.SyncedConversation{{ThreadID: "9991"}, {ThreadID: "9999", Type: model.ThreadGroup}}
	var got []string
	for _, chat := range withPinned(chats, map[networkid.PortalID]bool{"u:9991": true, "u:9999": true, "u:9983": true, "g:9998": true, "odd": true}) {
		got = append(got, string(portalID(chat.Type, chat.ThreadID)))
	}
	if strings.Join(got, " ") != "u:9991 g:9999 g:9998 u:9983 u:9999" || len(chats) != 2 {
		t.Errorf("got %v", got)
	}
}

func TestLocalOf(t *testing.T) {
	c := newTestClient()
	if c.localOf("u:9991") != nil {
		t.Error("nothing is known, but the room is told something")
	}
	c.setPinnedChat("u:9991", true)
	if c.localOf("u:9991") != nil {
		t.Error("a change alone is no list")
	}
	c.pinnedChats.known = true
	for chat, want := range map[networkid.PortalID]string{"u:9991": "m.favourite", "u:9992": ""} {
		if info := c.localOf(chat); info == nil || info.Tag == nil || string(*info.Tag) != want || info.MutedUntil != nil {
			t.Errorf("%s: %+v, want the tag %q", chat, info, want)
		}
	}
	c.mutes.known = true
	c.setPinnedChat("u:9991", false)
	if info := c.localOf("u:9991"); *info.Tag != "" || !info.MutedUntil.Equal(bridgev2.Unmuted) {
		t.Errorf("both known: %+v", info)
	}
}

func TestPinsDue(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		checked, connected time.Duration // ago, 0 for never
		want               bool
	}{
		{0, time.Hour, true}, {time.Minute, time.Hour, false}, {2 * time.Hour, time.Hour, true}, {25 * time.Hour, 48 * time.Hour, true}, {23 * time.Hour, 48 * time.Hour, false},
	} {
		var checked time.Time
		if test.checked != 0 {
			checked = now.Add(-test.checked)
		}
		if got := pinsDue(checked, now.Add(-test.connected), now); got != test.want {
			t.Errorf("checked %v ago, connected %v ago: %v", test.checked, test.connected, got)
		}
	}
}

func TestChangedPins(t *testing.T) {
	now := time.Now()
	state := roomPins{Pins: []pin{
		{ID: "3", Event: "$c", StandIn: "x"}, {ID: "2", Event: "$b"}, {ID: "4", Event: ""}, {ID: "1", Event: "$a", At: now.Add(-time.Minute)},
	}}
	if got := fmt.Sprint(state.events()); got != "[$a $b $c]" {
		t.Errorf("Matrix gets %s", got)
	}
	if list := (roomPins{}).events(); list == nil || len(list) != 0 {
		t.Error("no pins must be an empty list, not nothing")
	}
	for _, test := range []struct{ shown, removed, added string }{
		{"$a $b $c", "", ""}, {"$b $a $c", "", ""}, {"$a $c", "2", ""}, {"", "3 2 1", ""}, {"$a $b $c $d $e", "", "$d $e"}, {"$d", "3 2 1", "$d"},
	} {
		var shown []id.EventID
		for _, e := range strings.Fields(test.shown) {
			shown = append(shown, id.EventID(e))
		}
		removed, added := changedPins(state, shown, now)
		var gone, more []string
		for _, p := range removed {
			gone = append(gone, string(p.ID))
		}
		for _, e := range added {
			more = append(more, string(e))
		}
		if strings.Join(gone, " ") != test.removed || strings.Join(more, " ") != test.added {
			t.Errorf("%q: removed %v, added %v", test.shown, gone, more)
		}
	}
	// The app of the owner didn't know the newest one yet.
	state.Pins[0].At = now.Add(-time.Second)
	if removed, _ := changedPins(state, []id.EventID{"$a"}, now); slices.ContainsFunc(removed, func(p pin) bool { return p.ID == "3" }) {
		t.Error("a pin that just came from Zalo counts as taken away")
	}
}

func topic(kind model.GroupTopicType, params string) model.GroupTopic {
	return model.GroupTopic{ID: "1", Type: model.Int(kind), Params: model.JSONText(params)}
}

func TestStandInText(t *testing.T) {
	for _, test := range []struct {
		topic model.GroupTopic
		want  string
	}{
		{topic(model.GroupTopicMessage, `{"senderName":"An","msg_type":1,"title":"chào :v"}`), "📌 Pinned in Zalo: An: chào 😃"},
		{topic(model.GroupTopicMessage, `{"senderName":"An","msg_type":32,"thumb":"https://example.com/a.jpg"}`), "📌 Pinned in Zalo: An: 📷 Photo"},
		{topic(model.GroupTopicMessage, `{"senderName":"An","msg_type":46,"title":"a.pdf"}`), "📌 Pinned in Zalo: An: 📄 File: a.pdf"},
		{topic(model.GroupTopicMessage, `{"senderName":"An","msg_type":38,"title":"xem","href":"https://example.com/x"}`), "📌 Pinned in Zalo: An: 🔗 Link: xem\nhttps://example.com/x"},
		{topic(model.GroupTopicNote, `{"title":"Nội quy"}`), "📌 Pinned in Zalo: 📝 Note: Nội quy"},
		{topic(model.GroupTopicPoll, `{"pollId":5,"question":"Đi đâu?"}`), "📌 Pinned in Zalo: 📊 Poll: Đi đâu?"},
		{topic(model.GroupTopicReminder, `{"title":"Họp"}`), "📌 Pinned in Zalo: ☑️ Reminder: Họp"},
		{topic(model.GroupTopicMessage, `not JSON`), "📌 Pinned in Zalo"},
	} {
		if got := standInText(test.topic); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
	long := standInText(topic(model.GroupTopicNote, `{"title":"`+strings.Repeat("ộ", 900)+`"}`))
	if n := strings.Count(long, "ộ"); n != longestStandIn {
		t.Errorf("a long note has %d letters", n)
	}
}

func TestDescribePin(t *testing.T) {
	object := func(msgType, content string) *model.Quote {
		return &model.Quote{MsgType: msgType, Content: model.Content{Object: json.RawMessage(content)}}
	}
	for name, test := range map[string]struct {
		original *model.Quote
		want     model.PinnedContent
	}{
		"text":    {&model.Quote{MsgType: "webchat", Content: model.Content{Text: "chào"}}, model.PinnedContent{Title: "chào"}},
		"photo":   {object("chat.photo", `{"title":"biển","href":"https://example.com/h","thumb":"https://example.com/t","params":"{}"}`), model.PinnedContent{Title: "biển", Thumb: "https://example.com/t"}},
		"file":    {object("share.file", `{"title":"a.pdf","href":"https://example.com/h","params":"{\"fileSize\":\"5\"}"}`), model.PinnedContent{Title: "a.pdf", Extra: model.JSONText(`{"fileSize":"5"}`)}},
		"sticker": {object("chat.sticker", `{"id":1,"catId":2,"type":7}`), model.PinnedContent{Extra: model.JSONText(`{"id":1,"catId":2,"type":7}`)}},
		"place":   {object("chat.location.new", `{"title":"","description":"Hồ Gươm","params":"{}"}`), model.PinnedContent{Title: "Hồ Gươm"}},
		"voice":   {object("chat.voice", `{"href":"https://example.com/v","params":"{}"}`), model.PinnedContent{}},
		"link": {object("chat.link", `{"title":"xem","href":"https://example.com/x","thumb":"https://example.com/t","action":"open","params":"{}"}`),
			model.PinnedContent{Title: "xem", Href: "https://example.com/x", Thumb: "https://example.com/t", Extra: model.JSONText(`{"action":"open","params":"{}"}`)}},
	} {
		got := describePin(model.PinnedContent{}, test.original)
		if fmt.Sprintf("%+v %s", got, got.Extra) != fmt.Sprintf("%+v %s", test.want, test.want.Extra) {
			t.Errorf("%s: got %+v %s", name, got, got.Extra)
		}
	}
}

func TestReason(t *testing.T) {
	refused := func(code int) error { return fmt.Errorf("wrapped: %w", &zca.APIError{Code: code, Message: "nope"}) }
	for want, err := range map[string]error{
		"try again": refused(183), "between friends": refused(-20017), "error 5: nope": refused(5), "not connected": bridgev2.ErrNotLoggedIn,
		"doesn't have this message; this chat has": errors.Join(errNotInZalo, errTooManyPins),
	} {
		if got := reason(err); !strings.Contains(got, want) || strings.HasSuffix(got, "..") {
			t.Errorf("%v: %q", err, got)
		}
	}
}
