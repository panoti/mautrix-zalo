package connector

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestStickerNumber(t *testing.T) {
	info := &event.FileInfo{BridgedSticker: stickerInfo(model.StickerDetail{ID: 999011, CateID: 0, Type: 7})}
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var back event.FileInfo
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if set, sticker, kind, ok := parseSticker(&back); !ok || set != 0 || sticker != 999011 || kind != 7 {
		t.Errorf("%s became %d/%d/%d, %v", data, set, sticker, kind, ok)
	}
	if stickerInfo(model.StickerDetail{ID: 1}) != nil {
		t.Error("a sticker that can't be sent has a number")
	}
	for _, bad := range []string{"", "1/2", "1/2/3/4", "1/x/3", "1/-2/3", "+1/2/3", "1/0/3", "1/2/0", "1/99999999999999999999/3"} {
		if _, _, _, ok := parseSticker(&event.FileInfo{BridgedSticker: &event.BridgedSticker{Network: "zalo", ID: bad}}); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
	for _, other := range []*event.FileInfo{nil, {}, {BridgedSticker: &event.BridgedSticker{Network: "telegram", ID: "1/2/3"}}} {
		if _, _, _, ok := parseSticker(other); ok {
			t.Errorf("%+v was accepted", other)
		}
	}
}

func TestPackPositions(t *testing.T) {
	for name, c := range map[string]struct{ have, wanted, now, changed []int }{
		"first":         {nil, []int{5, 0}, []int{noSet, noSet}, nil},
		"same":          {[]int{5, 0}, []int{5, 0}, []int{5, 0}, nil},
		"added":         {[]int{5}, []int{6, 5}, []int{noSet, 5}, []int{0, 1}},
		"removed":       {[]int{5, 6, 7}, []int{5, 7}, []int{5, 7, noSet}, []int{1, 2}},
		"sorted":        {[]int{5, 6}, []int{6, 5}, []int{6, 5}, []int{0, 1}},
		"failed before": {[]int{5, noSet, 7}, []int{5, 6, 7}, []int{5, noSet, 7}, nil},
		"all gone":      {[]int{5}, nil, []int{noSet}, []int{0}},
	} {
		if now, changed := plan(c.have, c.wanted); !slices.Equal(now, c.now) || !slices.Equal(changed, c.changed) {
			t.Errorf("%s: %v, %v", name, now, changed)
		}
	}
}

func TestShowPacks(t *testing.T) {
	const space = id.RoomID("!space:bridge.test")
	read := func(text string) (data map[string]json.RawMessage) {
		if err := json.Unmarshal([]byte(text), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, c := range []struct {
		before string
		count  int
		want   string
	}{
		{`{}`, 1, `{"rooms":{"!space:bridge.test":{"zalo.000":{}}}}`},
		{`null`, 1, `{"rooms":{"!space:bridge.test":{"zalo.000":{}}}}`},
		{`{"rooms":null}`, 1, `{"rooms":{"!space:bridge.test":{"zalo.000":{}}}}`},
		{`{"a":1,"rooms":{"!b:bridge.test":{"":{"c":2}},"!space:bridge.test":{"mine":{},"zalo.000":{},"zalo.001":{}}}}`, 1,
			`{"a":1,"rooms":{"!b:bridge.test":{"":{"c":2}},"!space:bridge.test":{"mine":{},"zalo.000":{}}}}`},
		{`{"rooms":{"!space:bridge.test":{"zalo.000":{}}}}`, 1, `null`},
		{`{}`, 0, `null`},
	} {
		got, err := withPacks(read(c.before), space, c.count)
		if err != nil {
			t.Error(err)
		}
		if text, _ := json.Marshal(got); string(text) != c.want {
			t.Errorf("%s became %s", c.before, text)
		}
	}
	if _, err := withPacks(read(`{"rooms":[1]}`), space, 1); err == nil {
		t.Error("an unknown list was overwritten")
	}
}

func TestFindSets(t *testing.T) {
	store := []model.StickerCategoryInfo{{ID: 99901, Name: "Mèo Đen"}, {ID: 99902, Name: " Vịt Vàng "}, {ID: 99903, Name: "Vịt"}, {ID: 99904}}
	for words, want := range map[string]string{"meo den": "99901", "vit": "99903", "vit v": "99902", "99904": "99904", "gau": "", "e": "99901 99904"} {
		got := ""
		for _, m := range findSets(store, words) {
			if got != "" {
				got += " "
			}
			got += string(m.id)
		}
		if got != want {
			t.Errorf("%q finds %q, want %q", words, got, want)
		}
	}
}
