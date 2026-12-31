//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
	"maunium.net/go/mautrix/pushrules"
)

func chat(kind int, uid string) map[string]any { return map[string]any{"Kind": kind, "ID": uid} }

// sync asks the phone and returns what the bridge says in the end.
func (w *world) sync(admin id.RoomID) string {
	w.t.Helper()
	asked, done := len(w.find(admin, bot, "Your phone asks")), len(w.find(admin, bot, "Done: "))
	w.say(admin, "sync")
	w.eventually("the question on the phone", func() bool { return len(w.find(admin, bot, "Your phone asks")) == asked+1 })
	w.zalo("POST", "/phone?say=yes", nil, nil)
	w.eventually("the end of the sync", func() bool { return len(w.find(admin, bot, "Done: ")) == done+1 })
	return w.find(admin, bot, "Done: ")[done].Content.AsMessage().Body
}

func (w *world) reactions() (found []*event.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.events {
		if e.Type == event.EventReaction {
			found = append(found, e)
		}
	}
	return found
}

// oldReactions puts some on the messages from the phone, which nobody told the bridge about.
func (w *world) oldReactions(admin, room id.RoomID) {
	w.t.Helper()
	start := time.Now().Add(-24 * time.Hour)
	react := func(minute int, from, icon, number, app string) map[string]any {
		return map[string]any{"Kind": 0, "Data": map[string]any{
			"uidFrom": from, "idTo": map[bool]string{true: "9993", false: "0"}[from == "0"], "ts": fmt.Sprint(start.Add(time.Duration(minute) * time.Minute).UnixMilli()),
			"content": map[string]any{"rIcon": icon, "rMsg": []any{map[string]any{"gMsgID": number, "cMsgID": app}}},
		}}
	}
	w.zalo("POST", "/oldreactions", []any{
		react(1, "0", "/-heart", "801", "77801"),
		react(4, "9993", "", "802", "77802"), // taken back, and it comes first
		react(2, "9993", ":>", "802", "77802"),
		react(3, "9993", "/-strong", "803", "77803"), // here it has no number of Zalo's
		react(5, "9993", "/-heart", "5", "5"),        // on a message that isn't here
	}, nil)
	first := w.sync(admin)
	if strings.Contains(first, "didn't send") {
		w.t.Error(first)
	}
	on := func(sender id.UserID, text, emoji string) int {
		target, n := w.message(room, "", text).ID, 0
		for _, e := range w.reactions() {
			if about := e.Content.AsReaction().RelatesTo; e.Sender == sender && about.EventID == target && (emoji == "" || about.Key == emoji) {
				n++
			}
		}
		return n
	}
	w.eventually("the old reactions", func() bool {
		return on(w.client.UserID, "hôm kia hỏi", "❤️") == 1 && on(ghost("9993"), "không có số", "👍️") == 1
	})
	if n := on(ghost("9993"), "hôm kia đáp", ""); n != 0 {
		w.t.Error("a reaction that was taken back is there")
	}
	before := len(w.reactions())
	second := w.sync(admin)
	time.Sleep(1500 * time.Millisecond)
	if after := len(w.reactions()); after != before {
		w.t.Errorf("%d reactions came again", after-before)
	}
	if _, count, _ := strings.Cut(first, "as they are."); !strings.HasSuffix(second, count) || strings.Contains(count, " 0 old") {
		w.t.Errorf("the bridge said %q and then %q", first, second)
	}
}

// set is what mautrix-headless and Beeper's server send when a setting of the account changes.
func (w *world) set(room id.RoomID, kind string, content any) {
	w.t.Helper()
	body, _ := json.Marshal(map[string]any{"events": []any{}, "com.beeper.room_account_data": []any{
		map[string]any{"type": kind, "room_id": room, "sender": w.client.UserID, "origin_server_ts": time.Now().UnixMilli(), "content": content},
	}})
	address := fmt.Sprintf("http://127.0.0.1:29341/_matrix/app/v1/transactions/settings%d", time.Now().UnixNano())
	request, _ := http.NewRequest(http.MethodPut, address, strings.NewReader(string(body)))
	request.Header.Set("Authorization", "Bearer made-up-hs-token")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		w.t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		w.t.Fatal(response.Status)
	}
}

func (w *world) isMuted(room id.RoomID) bool {
	w.t.Helper()
	rule, err := w.client.GetPushRule(context.Background(), "global", pushrules.RoomRule, string(room))
	if err != nil && !errors.Is(err, mautrix.MNotFound) {
		w.t.Fatal(err)
	}
	return err == nil && rule != nil && rule.Enabled && !rule.Actions.Should().Notify
}

func (w *world) isMarked(room id.RoomID) bool {
	w.t.Helper()
	var mark event.MarkedUnreadEventContent
	err := w.client.GetRoomAccountData(context.Background(), room, event.AccountDataMarkedUnread.Type, &mark)
	if err != nil && !errors.Is(err, mautrix.MNotFound) {
		w.t.Fatal(err)
	}
	return mark.Unread
}

// changes checks what the bridge changed in Zalo so far.
func (w *world) changes(name string, want ...string) {
	w.t.Helper()
	got := func() string {
		var all []string
		for _, args := range w.calls(name) {
			all = append(all, string(args))
		}
		return strings.Join(all, "|")
	}
	w.eventually(fmt.Sprintf("%s in Zalo: %v", name, want), func() bool { return len(w.calls(name)) >= len(want) })
	time.Sleep(1500 * time.Millisecond)
	if got() != strings.Join(want, "|") {
		w.t.Errorf("%s in Zalo: %s, want %v", name, got(), want)
	}
}

func (w *world) settings(room id.RoomID) {
	w.t.Helper()
	const muteType, markType = "com.beeper.mute", "m.marked_unread"
	an := chat(0, "9991")
	mute := func(seconds int) { w.zalo("POST", "/mute", map[string]any{"Chat": an, "Seconds": seconds}, nil) }

	// From Zalo. What comes back from Matrix changes nothing there.
	mute(-1)
	w.eventually("the mute", func() bool { return w.isMuted(room) })
	w.set(room, muteType, map[string]any{"muted_until": -1})
	mute(0)
	w.eventually("the end of the mute", func() bool { return !w.isMuted(room) })
	w.set(room, muteType, map[string]any{})
	mute(4)
	w.eventually("the mute for a while", func() bool { return w.isMuted(room) })
	w.eventually("its end by itself", func() bool { return !w.isMuted(room) })
	w.changes("mute")

	// From Matrix, once each.
	w.set(room, muteType, map[string]any{"muted_until": -1})
	w.set(room, muteType, map[string]any{"muted_until": -1})
	w.changes("mute", "true")
	w.set(room, muteType, map[string]any{"muted_until": 0})
	w.changes("mute", "true", "false")

	mark := func(marked bool) { w.zalo("POST", "/mark", map[string]any{"Chat": an, "Marked": marked}, nil) }
	mark(true)
	w.eventually("the unread mark", func() bool { return w.isMarked(room) })
	w.set(room, markType, map[string]any{"unread": true})
	mark(false)
	w.eventually("the mark to go", func() bool { return !w.isMarked(room) })
	w.set(room, markType, map[string]any{"unread": false})
	w.changes("mark")
	w.set(room, markType, map[string]any{"unread": true})
	w.changes("mark", "true")
	w.set(room, markType, map[string]any{"unread": false})
	w.changes("mark", "true", "false")

	// A mute from the time without a connection.
	w.zalo("POST", "/drop", nil, nil)
	w.eventually("the end of the connection", func() bool { return !w.state().Connected })
	mute(-1)
	mark(true)
	w.zalo("POST", "/back", nil, nil)
	w.eventually("the settings that were missed", func() bool { return w.isMuted(room) && w.isMarked(room) })
}

// unreadChats starts over with chats that are unread in Zalo.
func (w *world) unreadChats(admin, an id.RoomID) {
	w.t.Helper()
	seen := func(kind int, uid, last string) map[string]any {
		return map[string]any{"Type": kind, "ThreadID": uid, "MsgID": last}
	}
	w.zalo("POST", "/seen", []any{seen(0, "9993", "801"), seen(0, "9981", "811"), seen(0, "9982", "820")}, nil)
	w.zalo("POST", "/mute", map[string]any{"Chat": chat(1, "9998"), "Seconds": -1}, nil)
	w.zalo("POST", "/mark", map[string]any{"Chat": chat(1, "9998"), "Marked": true}, nil)
	w.zalo("POST", "/pinchat", map[string]any{"Chat": chat(0, "9983"), "Pinned": true}, nil)
	w.zalo("POST", "/pinchat", map[string]any{"Chat": chat(0, "9984"), "Pinned": true}, nil) // not on the phone
	group := func() id.RoomID {
		found := w.find("", ghost("9992"), "nhóm hôm kia")
		return found[len(found)-1].RoomID
	}
	before := group()
	w.eventually("the settings of the group", func() bool { return w.isMuted(before) && w.isMarked(before) })
	w.say(admin, "delete-all-portals")
	w.eventually("the rooms to go", func() bool {
		rooms, err := w.client.JoinedRooms(context.Background())
		return err == nil && !slices.Contains(rooms.JoinedRooms, before) && !slices.Contains(rooms.JoinedRooms, an)
	})
	if said := w.sync(admin); !strings.HasPrefix(said, "Done: 5 chats have their room now, 2 of them unread, 1 muted, 2 pinned.") {
		w.t.Errorf("the bridge said %q", said)
	}
	room := w.message("", ghost("9981"), "chưa đọc hai").RoomID
	count := func() int {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.unread[room]
	}
	w.eventually("two unread messages", func() bool { return count() == 2 })
	if old := w.message("", ghost("9981"), "đọc rồi"); old.RoomID != room {
		w.t.Error("the message that was read is in another room")
	}
	w.eventually("the settings in the new room", func() bool { return group() != before && w.isMuted(group()) && w.isMarked(group()) })
	pinned := w.message("", ghost("9983"), "lâu rồi").RoomID
	w.eventually("the pin of the new room", func() bool { return w.isFavourite(pinned) })
	if w.isFavourite(room) {
		w.t.Error("a chat that isn't pinned is")
	}
	w.mayPin(pinned, 0)
	joined := func() []*event.Event {
		w.mu.Lock()
		defer w.mu.Unlock()
		return slices.DeleteFunc(slices.Clone(w.events), func(e *event.Event) bool {
			return e.Type != event.StateMember || e.GetStateKey() != string(ghost("9984")) || e.Content.AsMember().Membership != event.MembershipJoin
		})
	}
	w.eventually("a room for the pinned chat without messages", func() bool { return len(joined()) == 1 && w.isFavourite(joined()[0].RoomID) })
	w.mayPin(group(), 50)
	if len(w.find("", "", "cũ quá")) != 0 {
		w.t.Error("more unread chats than wanted")
	}
	// Read on the phone, up to a message that isn't here.
	w.zalo("POST", "/read", map[string]any{"Chats": []any{seen(0, "9981", "815")}}, nil)
	w.eventually("the room to be read", func() bool { return count() == 0 })
}
