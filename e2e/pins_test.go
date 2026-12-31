//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func (w *world) isFavourite(room id.RoomID) bool {
	w.t.Helper()
	tags, err := w.client.GetTags(context.Background(), room)
	if err != nil && !errors.Is(err, mautrix.MNotFound) {
		w.t.Fatal(err)
	}
	_, ok := tags.Tags[event.RoomTagFavourite]
	return ok
}

func (w *world) pinnedChats(admin, an, group, other id.RoomID) {
	w.t.Helper()
	const tagType = "m.tag"
	pin := func(kind int, uid string, on bool) {
		w.zalo("POST", "/pinchat", map[string]any{"Chat": chat(kind, uid), "Pinned": on}, nil)
	}
	favourite, nothing := map[string]any{"tags": map[string]any{"m.favourite": map[string]any{}}}, map[string]any{"tags": map[string]any{}}

	// From Zalo. What comes back from Matrix changes nothing there.
	pin(0, "9991", true)
	w.eventually("the pinned chat", func() bool { return w.isFavourite(an) })
	w.set(an, tagType, favourite)
	pin(0, "9991", false)
	w.eventually("the end of the pinned chat", func() bool { return !w.isFavourite(an) })
	w.set(an, tagType, nothing)
	w.changes("pinchat")

	// From Matrix, once each.
	w.set(an, tagType, favourite)
	w.set(an, tagType, favourite)
	w.changes("pinchat", "true")
	w.set(an, tagType, nothing)
	w.changes("pinchat", "true", "false")

	// More than Zalo allows.
	pin(1, "9999", true)
	pin(0, "9993", true)
	w.eventually("two pinned chats", func() bool { return w.isFavourite(group) && w.isFavourite(other) })
	if err := w.client.AddTag(context.Background(), an, event.RoomTagFavourite, 0.5); err != nil {
		w.t.Fatal(err)
	}
	w.set(an, tagType, favourite)
	w.message(admin, bot, "I couldn't pin An in Zalo")
	w.eventually("the refused pin to go", func() bool { return !w.isFavourite(an) })
	w.set(an, tagType, nothing)
	w.changes("pinchat", "true", "false", "true")

	// Changed while there is no connection.
	w.zalo("POST", "/drop", nil, nil)
	w.eventually("the end of the connection", func() bool { return !w.state().Connected })
	pin(1, "9999", false)
	pin(0, "9993", false)
	w.zalo("POST", "/back", nil, nil)
	w.eventually("the changes that were missed", func() bool { return !w.isFavourite(group) && !w.isFavourite(other) })
}

// bar is what is pinned in a room, with the words of each message. The app shows the last one.
func (w *world) bar(room id.RoomID) (events []id.EventID) {
	w.t.Helper()
	var content event.PinnedEventsEventContent
	err := w.client.StateEvent(context.Background(), room, event.StatePinnedEvents, "", &content)
	if err != nil && !errors.Is(err, mautrix.MNotFound) {
		w.t.Fatal(err)
	}
	return content.Pinned
}

func (w *world) setBar(room id.RoomID, events ...id.EventID) {
	w.t.Helper()
	content := &event.PinnedEventsEventContent{Pinned: append([]id.EventID{}, events...)}
	if _, err := w.client.SendStateEvent(context.Background(), room, event.StatePinnedEvents, "", content); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) expectBar(what string, room id.RoomID, want ...id.EventID) {
	w.t.Helper()
	w.eventually(what, func() bool { return slices.Equal(w.bar(room), want) })
	time.Sleep(time.Second)
	if got := w.bar(room); !slices.Equal(got, want) {
		w.t.Errorf("%s: the bar changed to %v, want %v", what, got, want)
	}
}

func (w *world) mayPin(room id.RoomID, want int) {
	w.t.Helper()
	w.eventually(fmt.Sprintf("the level to pin to be %d", want), func() bool {
		var levels event.PowerLevelsEventContent
		err := w.client.StateEvent(context.Background(), room, event.StatePowerLevels, "", &levels)
		level, ok := levels.Events[event.StatePinnedEvents.Type]
		return err == nil && ok && level == want
	})
}

func (w *world) isGone(room id.RoomID, target id.EventID) bool {
	e, err := w.client.GetEvent(context.Background(), room, target)
	return err == nil && e.Unsigned.RedactedBecause != nil
}

func (w *world) pinnedMessages(an, group, closed id.RoomID) {
	w.t.Helper()
	ours := chat(1, "9999")
	pin := func(of map[string]any, topicID, kind int, params any) {
		text, _ := json.Marshal(params)
		w.zalo("POST", "/pin", map[string]any{"Chat": of, "ID": topicID, "Type": kind, "Params": string(text)}, nil)
	}
	unpin := func(of map[string]any, topicID int) {
		w.zalo("POST", "/pin", map[string]any{"Chat": of, "ID": topicID}, nil)
	}
	w.mayPin(group, 0)
	w.mayPin(an, 0)

	// From Zalo: a message of the room, a note, and a message from before the room.
	number := w.receive(1, "9992", "9999", "ghim cái này", nil)
	first := w.message(group, ghost("9992"), "ghim cái này").ID
	pin(ours, 11, 2, map[string]any{"client_msg_id": "77" + number, "global_msg_id": number, "senderUid": "9992", "senderName": "Bình", "title": "ghim cái này", "msg_type": 1})
	w.expectBar("a pinned message", group, first)
	pin(ours, 12, 0, map[string]any{"title": "Nội quy"})
	note := w.message(group, bot, "📌 Pinned in Zalo: 📝 Note: Nội quy")
	w.expectBar("a pinned note", group, first, note.ID)
	if note.Content.AsMessage().MsgType != event.MsgNotice {
		w.t.Error("what stands for a pin makes a noise")
	}
	pin(ours, 13, 2, map[string]any{"client_msg_id": "775", "global_msg_id": "5", "senderUid": "9992", "senderName": "Bình", "title": "ngày xưa", "msg_type": 1})
	old := w.message(group, bot, "Bình: ngày xưa").ID
	w.expectBar("an old message", group, first, note.ID, old)
	unpin(ours, 13)
	w.expectBar("the old message is unpinned", group, first, note.ID)
	w.eventually("what stood for it to go", func() bool { return w.isGone(group, old) })
	w.changes("pin")
	w.changes("unpin")

	// From Matrix. Not at once: a pin that just came from Zalo can't be meant.
	time.Sleep(5 * time.Second)
	w.setBar(group, first)
	w.changes("unpin", `"12"`)
	w.expectBar("the note is unpinned", group, first)
	w.eventually("the note to go", func() bool { return w.isGone(group, note.ID) })
	second := w.message(group, ghost("9992"), "nhóm lỡ").ID
	w.zalo("POST", "/hurry", nil, nil) // the first try comes too late
	w.setBar(group, first, second)
	w.eventually("two tries", func() bool { return len(w.calls("pin")) == 2 })
	if said := string(w.calls("pin")[1]); !strings.HasSuffix(said, `Đường Bình: nhóm lỡ"`) {
		w.t.Errorf("pinned %s", said)
	}
	w.expectBar("a message pinned here", group, first, second)
	third := w.message(group, ghost("9992"), "xem đậm").ID
	w.setBar(group, first, second, third)
	w.expectBar("three pins", group, first, second, third)
	w.setBar(group, first, second, third, w.say(group, "cái thứ tư"))
	w.message(group, bot, "as many pins as Zalo allows")
	w.expectBar("one too many", group, first, second, third)
	if n := len(w.calls("pin")); n != 3 {
		w.t.Errorf("%d calls to pin, want 3", n)
	}
	w.setBar(group, first, second, third, w.message(group, bot, "as many pins as Zalo allows").ID)
	w.message(group, bot, "Zalo doesn't have this message")
	w.expectBar("a notice can't be pinned", group, first, second, third)

	// One person, and one who doesn't allow it.
	mine := w.message(an, w.client.UserID, "chào An").ID
	w.setBar(an, mine)
	w.eventually("the pin in a chat with one person", func() bool { return len(w.calls("pin")) == 4 })
	w.expectBar("an own message", an, mine)
	w.setBar(closed, w.message(closed, ghost("9993"), "hôm kia hỏi").ID)
	w.message(closed, bot, "only between friends")
	w.expectBar("no pins between strangers", closed)

	// A restart changes nothing. What happened meanwhile comes with the next message.
	w.stopBridge()
	w.startBridge()
	w.eventually("the connection", func() bool { return w.state().Connected })
	w.receive(1, "9992", "9999", "sau khi khởi động", nil)
	w.message(group, ghost("9992"), "sau khi khởi động")
	time.Sleep(3 * time.Second)
	w.expectBar("the bar after a restart", group, first, second, third)
	w.expectBar("the other bar after a restart", an, mine)
	w.changes("pin")
	w.changes("unpin")
}
