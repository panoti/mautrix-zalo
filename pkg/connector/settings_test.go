package connector

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

func TestChooseChats(t *testing.T) {
	chat := func(id, last string) api.SyncedConversation {
		return api.SyncedConversation{ThreadID: model.ID(id), LastMsgID: model.ID(last)}
	}
	group := api.SyncedConversation{ThreadID: "9994", Type: model.ThreadGroup, LastMsgID: "30"}
	all := []api.SyncedConversation{
		chat("9991", "90"), chat("", "80"), chat("9992", "70"), chat("9993", "60"), chat("9994", "100"), group, chat("9995", ""), chat("9996", "20"), chat("9997", "10"),
	}
	seen := lastSeen{}
	seen.add([]model.LastSeen{
		{ThreadID: "9991", MsgID: "1"},
		{ThreadID: "9993", MsgID: "60"}, // read
		{ThreadID: "9994", MsgID: "99"}, // fewer digits, older
		{Type: model.ThreadGroup, ThreadID: "9994", MsgID: "31"},
		{ThreadID: "9995", MsgID: "1"}, // the number of its last message isn't known
		{ThreadID: "9997", MsgID: "9"},
	})
	none := func(networkid.PortalID) bool { return false }
	some := func(chat networkid.PortalID) bool { return chat == "u:9991" || chat == "g:9994" || chat == "u:9996" }
	for _, test := range []struct {
		pinned           func(networkid.PortalID) bool
		seen             lastSeen
		most, mostUnread int
		want             string
	}{
		{none, seen, 2, 20, "9991 9992 9994 9997"}, {none, seen, 2, 1, "9991 9992 9994"}, {none, seen, 2, 0, "9991 9992"},
		{none, seen, 1, 5, "9991 9994 9997"}, {none, lastSeen{}, 3, 20, "9991 9992 9993"},
		{none, seen, 100, 20, "9991 9992 9993 9994 9994 9995 9996 9997"},
		{some, seen, 2, 1, "9991 9992 9994 9994 9996"}, {some, seen, 1, 0, "9991 9994 9996"},
	} {
		var got []string
		for _, chat := range chooseChats(all, test.pinned, test.seen, test.most, test.mostUnread) {
			got = append(got, string(chat.ThreadID))
		}
		if strings.Join(got, " ") != test.want {
			t.Errorf("%d and %d: %v, want %s", test.most, test.mostUnread, got, test.want)
		}
	}
	if len(all) != 9 || all[1].ThreadID != "" {
		t.Error("the list was changed")
	}
}

func TestReadUntil(t *testing.T) {
	// "o" is an own message, the numbers are ids, a leading "c" means that only the app's number is known.
	list := func(texts string) (messages []*model.Message) {
		for i, id := range strings.Fields(texts) {
			m := &model.Message{Data: model.MessageData{TS: model.Timestamp(fmt.Sprint(1000 * (i + 1)))}}
			id, m.IsSelf = strings.CutPrefix(id, "o")
			if app, only := strings.CutPrefix(id, "c"); only {
				m.Data.CliMsgID = model.ID(app)
			} else {
				m.Data.MsgID = model.ID(id)
			}
			messages = append(messages, m)
		}
		return messages
	}
	for _, test := range []struct {
		messages, seen, seenApp string
		read                    int
	}{
		{"11 12 13", "13", "", 3},
		{"11 12 13", "12", "", 2},
		{"9 10 11", "9", "", 1},   // as numbers, not as text
		{"11 13 14", "12", "", 1}, // taken back since then
		{"11 12 13", "5", "", 0},
		{"11 o12 13", "11", "", 2},
		{"11 12 oc7", "11", "", 3},
		{"11 c8 12", "11", "", 1},
		{"11 c8 12", "10", "8", 2},
		{"", "5", "", 0},
	} {
		seen := &model.LastSeen{MsgID: model.ID(test.seen), CliMsgID: model.ID(test.seenApp)}
		if read := countRead(list(test.messages), seen); read != test.read {
			t.Errorf("%q read up to %s: %d", test.messages, test.seen, read)
		}
	}
	if countRead(list("11 12"), nil) != 2 {
		t.Error("unread without knowing it")
	}
}

func TestFoldReactions(t *testing.T) {
	c := newTestClient()
	c.login.ID = "9990"
	react := func(at int, from, icon string, groupChat bool, targets ...string) *model.Reaction {
		r := &model.Reaction{IsGroup: groupChat, ThreadID: "9991", Data: model.ReactionData{UIDFrom: model.ID(from), TS: model.Timestamp(fmt.Sprint(at)), Content: model.ReactionContent{RIcon: icon}}}
		for _, target := range targets {
			id, app, _ := strings.Cut(target, "/")
			r.Data.Content.RMsg = append(r.Data.Content.RMsg, model.ReactionTarget{GMsgID: model.ID(id), CMsgID: model.ID(app)})
		}
		return r
	}
	got := c.foldReactions([]*model.Reaction{
		react(5, "9991", "/-strong", false, "11/1"),
		react(1, "9991", "/-heart", false, "11/1", "12/2"),
		react(3, "9991", "", false, "11/1"),
		react(2, "9990", "/-heart", false, "11/1"),
		react(4, "9990", "/-heart", false, "11/1"),
		react(6, "9991", ":>", true, "11/1"),
		react(7, "9991", ":>", false, "/8"),
		react(8, "", ":>", false, "11/1"),
		react(9, "9991", ":>", false, "/"),
	})
	var texts []string
	for _, m := range got {
		text := fmt.Sprintf("%d %s/%s", m.kind, m.id, m.cliID)
		for _, from := range []networkid.UserID{"9990", "9991"} {
			if user := m.users[from]; user != nil {
				text += fmt.Sprintf(" %s:%v", from, user.HasAllReactions)
				for _, reaction := range user.Reactions {
					text += fmt.Sprintf(" %s@%d", reaction.EmojiID, reaction.Timestamp.UnixMilli())
					if reaction.Sender.IsFromMe != (from == "9990") {
						t.Error("wrong sender", reaction.Sender)
					}
				}
			}
		}
		texts = append(texts, text)
	}
	want := []string{
		"0 11/1 9990:false /-heart@2 9991:true /-strong@5", "0 12/2 9991:false /-heart@1", "1 11/1 9991:false :>@6", "0 /8 9991:false :>@7",
	}
	if !slices.Equal(texts, want) {
		t.Errorf("got  %q\nwant %q", texts, want)
	}
}

func TestMuteEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTestClient()
		muted := func(chat networkid.PortalID) bool { return c.muteOf(chat).MutedUntil.Equal(event.MutedForever) }
		if c.muteOf("x") != nil {
			t.Error("known before the list came")
		}
		c.mutes.known = true
		// These are no names of chats, so that nothing goes to the framework, which isn't there.
		c.setMute("a", true, time.Now().Add(time.Hour))
		c.setMute("b", true, time.Now().Add(2*time.Hour))
		c.setMute("c", true, time.Time{})
		c.setMute("d", true, time.Now().Add(time.Minute))
		c.setMute("d", false, time.Time{})
		state := func() (state string) {
			synctest.Wait()
			for _, chat := range []networkid.PortalID{"a", "b", "c", "d"} {
				if muted(chat) {
					state += string(chat)
				}
			}
			return state
		}
		for _, step := range []struct {
			wait time.Duration
			want string
		}{{0, "abc"}, {59 * time.Minute, "abc"}, {2 * time.Minute, "bc"}, {time.Hour, "c"}, {1000 * time.Hour, "c"}} {
			time.Sleep(step.wait)
			if got := state(); got != step.want {
				t.Errorf("after %v more: %s, want %s", step.wait, got, step.want)
			}
		}
		if !c.muteOf("a").MutedUntil.Equal(bridgev2.Unmuted) {
			t.Error("the end is not said")
		}
		if c.mutes.timer != nil {
			t.Error("a timer without a reason")
		}
	})
}

func TestLatest(t *testing.T) {
	for changesFor, want := range map[int]int{0: 1, 1: 2, 2: 3, 10: maxListTries} {
		var changes atomic.Int64
		tries := 0
		got, err := latest(&changes, func() (int, error) {
			if tries++; tries <= changesFor {
				changes.Add(1)
			}
			return tries, nil
		})
		if got != want || err != nil {
			t.Errorf("%d changes: list %d, want %d", changesFor, got, want)
		}
	}
	var changes atomic.Int64
	failed := errors.New("failed")
	if _, err := latest(&changes, func() (int, error) { changes.Add(1); return 0, failed }); !errors.Is(err, failed) {
		t.Error(err)
	}
}

type reactionAccount struct {
	Account
	c     *ZaloClient
	pages map[model.ID]*model.OldReactions
	asked []string
}

func (a *reactionAccount) RequestOldReactions(_ context.Context, kind model.ThreadType, after model.ID) error {
	a.asked = append(a.asked, fmt.Sprintf("%d:%s", kind, after))
	page := &model.OldReactions{}
	if kind == model.ThreadUser {
		page = a.pages[after]
	}
	if page == nil {
		return nil // no answer
	}
	answer := *page
	answer.IsGroup = kind == model.ThreadGroup
	a.c.gotOldReactions(&model.OldReactions{IsGroup: !answer.IsGroup}) // one of the other kind, from the catching up
	a.c.gotOldReactions(&answer)
	return nil
}

func TestFetchOldReactions(t *testing.T) {
	page := func(more bool, last model.ID) *model.OldReactions {
		return &model.OldReactions{More: more, LastActionID: last}
	}
	for name, test := range map[string]struct {
		pages map[model.ID]*model.OldReactions
		want  string
		fails bool
	}{
		"pages":      {map[model.ID]*model.OldReactions{"1": page(true, "5"), "5": page(true, "7"), "7": page(false, "8")}, "0:1 0:5 0:7 1:1", false},
		"no end":     {map[model.ID]*model.OldReactions{"1": page(true, "5"), "5": page(true, "5")}, "0:1 0:5 1:1", false},
		"no answer":  {map[model.ID]*model.OldReactions{"1": page(true, "5")}, "0:1 0:5 1:1", true},
		"no numbers": {map[model.ID]*model.OldReactions{"1": page(true, "")}, "0:1 1:1", false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newTestClient()
				account := &reactionAccount{c: c, pages: test.pages}
				count, err := c.fetchOldReactions(t.Context(), account)
				if count != 0 || (err != nil) != test.fails || strings.Join(account.asked, " ") != test.want {
					t.Errorf("asked %v, got %d, %v", account.asked, count, err)
				}
				if c.gotOldReactions(page(false, "")) {
					t.Error("still waiting")
				}
			})
		})
	}
}
