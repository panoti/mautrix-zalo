package msgconv

import (
	"reflect"
	"testing"

	"github.com/panoti/zca-go/model"
)

func TestWithEmoji(t *testing.T) {
	for text, want := range map[string]string{
		"/-strong":                               "👍️",
		"được đâu anh :v":                        "được đâu anh 😃",
		"haha:D":                                 "haha😁",
		":V /-HEART":                             "😃 ❤️",
		"/-strong/-heart:v:v cảm ơn":             "👍️❤️😃😃 cảm ơn",
		"/-rosecảm ơn":                           "🌹cảm ơn",
		"vui quá :)))":                           "vui quá 🤣)",
		"được 10:)em":                            "được 10🙂em",
		":-(( :(( :(":                            "😭 😢 🙁",
		"_()_ x-) 8-) :-bye --b":                 "🙏 😏 😎 👋 😥",
		"8*) và 8*":                              "🤤 và 🥺",
		"😅 :o\n:3":                               "😅 😮\n😊",
		"":                                       "",
		"12:30, 2:3, 8*5, 18*":                   "12:30, 2:3, 8*5, 18*",
		"giá:$5, ở:đây, a ;desc":                 "giá:$5, ở:đây, a ;desc",
		"m\u00e0:o\u0302 --big max-)":            "m\u00e0:o\u0302 --big max-)",
		"xem https://example.com/a/-v:o?b=:) :)": "xem https://example.com/a/-v:o?b=:) 🙂",
		"www.example.com/-ok\n(http://a.test/:v) :v": "www.example.com/-ok\n(http://a.test/:v) 😃",
	} {
		if got := WithEmoji(text); got != want {
			t.Errorf("%q becomes %q, want %q", text, got, want)
		}
	}
}

func TestReplaceCodes(t *testing.T) {
	// "@:v" is a name. The styles are: a word after a code, a code with half of the next one, a code from its middle.
	got := replaceCodes(Text{
		Text:     "/-strong @:v đậm :v/-heart",
		Styles:   []model.Style{{Start: 13, Len: 3, St: "b"}, {Start: 17, Len: 5, St: "i"}, {Start: 18, Len: 1, St: "u"}, {Start: 0, Len: 26, St: "s"}},
		Mentions: []model.Mention{{Pos: 9, UID: "9991", Len: 3}},
	})
	want := Text{
		Text:     "👍️ @:v đậm 😃❤️",
		Styles:   []model.Style{{Start: 8, Len: 3, St: "b"}, {Start: 12, Len: 4, St: "i"}, {Start: 12, Len: 2, St: "u"}, {Start: 0, Len: 16, St: "s"}},
		Mentions: []model.Mention{{Pos: 4, UID: "9991", Len: 3}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	for code, emoji := range pictures {
		if WithEmoji(code) != emoji {
			t.Errorf("%q alone becomes %q", code, WithEmoji(code))
		}
	}
}
