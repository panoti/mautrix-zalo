//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const elsewhere = id.RoomID("!elsewhere:" + domain)

// prepareStickers is for before the login: the account uses a pack of another room, and the pictures can be downloaded.
func (w *world) prepareStickers() {
	w.t.Helper()
	w.offer("still.png", w.make("still.png", "-i", "testsrc=d=1:s=130x130", "-frames:v", "1"))
	err := w.client.SetAccountData(context.Background(), event.AccountDataUnstableImagePackRooms.Type, map[string]any{
		"rooms": map[id.RoomID]any{elsewhere: map[string]any{"": map[string]any{}}}, "other": "stays",
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

// packs returns the packs that apps show: those of the space that the account's list names, in the order of their names.
func (w *world) packs() (packs []*event.ImagePackEventContent) {
	w.t.Helper()
	var list struct {
		Rooms map[id.RoomID]map[string]any `json:"rooms"`
		Other string                       `json:"other"`
	}
	if err := w.client.GetAccountData(context.Background(), event.AccountDataUnstableImagePackRooms.Type, &list); err != nil {
		w.t.Fatal(err)
	}
	if list.Other != "stays" || list.Rooms[elsewhere] == nil {
		w.t.Fatalf("the account lost other packs: %+v", list)
	}
	delete(list.Rooms, elsewhere)
	for room, keys := range list.Rooms {
		for i := range len(keys) {
			var pack event.ImagePackEventContent
			err := w.client.StateEvent(context.Background(), room, event.StateUnstableImagePack, fmt.Sprintf("zalo.%03d", i), &pack)
			if err == nil && len(pack.Images) > 0 {
				packs = append(packs, &pack)
			}
		}
	}
	return packs
}

func names(packs []*event.ImagePackEventContent) string {
	var names []string
	for _, pack := range packs {
		names = append(names, pack.Metadata.DisplayName)
	}
	return strings.Join(names, ", ")
}

func (w *world) shows(want string) []*event.ImagePackEventContent {
	w.t.Helper()
	var packs []*event.ImagePackEventContent
	w.eventually("the stickers "+want, func() bool {
		packs = w.packs()
		return names(packs) == want
	})
	return packs
}

// stickers checks the packs, sending from them, and the commands.
func (w *world) stickers(admin, an, group id.RoomID) {
	t, ctx := w.t, context.Background()
	packs := w.shows("Vịt Vàng, Mèo con")
	duck := packs[0].Images["zalo_99902_000"]
	if duck == nil || len(packs[0].Images) != 2 || duck.Body != "hình 1" || duck.Info == nil || duck.Info.BridgedSticker == nil ||
		duck.Info.BridgedSticker.ID != "99902/999021/7" || !slices.Equal(packs[0].Metadata.Usage, []event.ImagePackUsage{event.ImagePackUsageSticker}) {
		t.Fatalf("the pack is %+v with %+v", packs[0], duck)
	}
	if data := w.fetch(duck.URL); len(data) == 0 {
		t.Error("a sticker has no picture")
	}
	if n := len(w.calls("set")); n != 2 {
		t.Errorf("%d sets were asked for, want 2", n)
	}

	// From a pack to Zalo. The event has the same info as in the pack, as FluffyChat does it.
	pick := func(room id.RoomID, image *event.ImagePackImage) {
		t.Helper()
		content := &event.MessageEventContent{Body: image.Body, URL: image.URL, Info: image.Info}
		if _, err := w.client.SendMessageEvent(ctx, room, event.EventSticker, content); err != nil {
			t.Fatal(err)
		}
	}
	sent := len(w.state().Sent)
	pick(an, duck)
	w.eventually("the sticker in Zalo", func() bool { return has(w.calls("sendsticker"), "99902/999021/7 in 0") })
	pick(group, duck)
	w.eventually("the sticker in the group", func() bool { return has(w.calls("sendsticker"), "99902/999021/7 in 1") })
	time.Sleep(time.Second)
	if n := len(w.calls("sendsticker")); n != 2 || len(w.state().Sent) != sent {
		t.Errorf("%d stickers and %d pictures were sent, want 2 and none", n, len(w.state().Sent)-sent)
	}
	if e := w.any(func(e *event.Event) bool {
		return e.Type == event.EventSticker && e.Sender == w.client.UserID && e.Content.Raw["fi.mau.double_puppet_source"] != nil
	}); e != nil {
		t.Errorf("a sent sticker came back: %v", e.Content.Raw)
	}
	pick(an, packs[0].Images["zalo_99902_001"])
	w.eventually("the refused sticker as a picture", func() bool { s := w.state().Sent; return len(s) == sent+1 && len(s[sent].Files) == 1 })

	// One is removed, one is new and comes first, one moves. Only the new one is copied.
	w.zalo("POST", "/stickers", []int{99903, 99902}, nil)
	packs = w.shows("Gấu, Vịt Vàng")
	if moved := packs[1].Images["zalo_99902_000"]; moved == nil || moved.URL != duck.URL {
		t.Errorf("a pack that moved has other pictures: %+v", moved)
	}
	if n := len(w.calls("set")); n != 3 {
		t.Errorf("%d sets were asked for, want 3", n)
	}

	// Sets that are only here.
	w.say(admin, "stickers find dau do")
	w.message(admin, bot, "99904")
	w.say(admin, "stickers add dau do")
	w.message(admin, bot, "Đậu Đỏ is added.")
	w.shows("Gấu, Vịt Vàng, Đậu Đỏ")
	w.say(admin, "stickers")
	if list := w.message(admin, bot, "2 sets installed in Zalo, 1 more only here").Content.AsMessage().Body; !strings.Contains(list, "Gấu") {
		t.Errorf("a set that is not in the store has no name: %q", list)
	}
	w.say(admin, "stickers remove gau")
	w.message(admin, bot, "Gấu is installed in Zalo. Remove it there")
	w.say(admin, "stickers remove 99904")
	w.message(admin, bot, "Đậu Đỏ is removed.")
	w.shows("Gấu, Vịt Vàng")
}

// stickersStay is for after a restart: the packs are there and nothing is copied again.
func (w *world) stickersStay() {
	w.t.Helper()
	w.eventually("the bridge to look at the sets", func() bool { return len(w.calls("installed")) > 0 })
	time.Sleep(time.Second)
	if n := len(w.calls("set")); n != 0 {
		w.t.Errorf("%d sets were copied again", n)
	}
	w.shows("Gấu, Vịt Vàng")
}
