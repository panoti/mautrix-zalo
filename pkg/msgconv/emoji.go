package msgconv

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/panoti/zca-go/model"
)

// pictures are the codes that Zalo's apps show as a picture, in texts and as reactions, with the emoji that comes closest
// to what they show. The apps also know them in capitals.
var pictures = map[string]string{
	":d": "😁", ":')": "😂", ":-*": "😘", "/-heart": "❤️", "/-strong": "👍️", ":3": "😊", "--b": "😥", ":b": "😍", ";d": "🤔", ":~": "😖",
	":>": "😆", ";p": "🤭", ":*": "😚", ";o": "🙄", ":((": "😢", ":)": "🙂", ":p": "😜", ":$": "☺️", ":-h": "😡", ":-((": "😭",
	"x-)": "😏", "8-)": "😎", ";-d": "😌", ":q": "😫", ":(": "🙁", "b-)": "😁", ";?": "🤨", ":|": "😑", ";xx": "🔨", ":--|": "😔",
	";g": "😋", ":o": "😮", ":z": "😴", ":l": "😒", "p-(": "😟", ":-bye": "👋", ":x": "🤐", "|-)": "😪", ":wipe": "😓", ":!": "😱",
	"8*": "🥺", ":-dig": "👃", ":t": "🤮", "&-(": "😰", ";-)": "😉", ":handclap": "🙏", ">-|": "😠", ":-f": "😵", ":-l": "😒", ":-r": "😤",
	";-/": "🤕", ";-x": "🤫", ":-o": "🥱", ";-s": "🤬", "8*)": "🤤", ";!": "🌚", ";f": "💪", ":;": "🚬", ":v": "😃", ";-a": "😱",
	":-<": "🙁", ":))": "🤣", "$-)": "🤑", ";-!": "💀", "/-showlove": "🥰", "/-beer": "🍺", "/-coffee": "☕️", "/-rose": "🌹",
	"/-fade": "🥀", "/-bd": "🔪", "/-bome": "💣️", "/-cake": "🎂", "/-break": "💔", "/-shit": "💩", "/-li": "⚡️", "/-weak": "👎️",
	"/-ok": "👌", "/-v": "✌️", "/-thanks": "👏", "/-punch": "✊", "/-share": "🤝", "_()_": "🙏", "/-no": "☝️", "/-bad": "👎️",
	"/-loveu": "🤟", "/-flag": "🇻🇳", ":-|": "🥵", ":+": "🥷", ";8": "😫",
}

// codes are those of a first letter, the longest first.
var codes = map[byte][]string{}

func init() {
	for code, emoji := range pictures {
		if capitals := strings.ToUpper(code); capitals != code {
			pictures[capitals] = emoji
		}
	}
	for code := range pictures {
		codes[code[0]] = append(codes[code[0]], code)
	}
	for _, list := range codes {
		slices.SortFunc(list, func(a, b string) int { return len(b) - len(a) })
	}
}

// codeAt returns the code at a place in a text, or nothing. Many are also normal writing: 12:30, a:b, 8*5. Those that end
// with a bracket and those with a name are clear, the others must stand apart from numbers and words.
func codeAt(text string, at int) string {
	before, _ := utf8.DecodeLastRuneInString(text[:at])
	for _, code := range codes[text[at]] {
		if !strings.HasPrefix(text[at:], code) {
			continue
		}
		if strings.HasPrefix(code, "/-") {
			return code
		}
		after, _ := utf8.DecodeRuneInString(text[at+len(code):])
		first, last := rune(code[0]), code[len(code)-1]
		bracket := last == ')' || last == '('
		switch {
		case isWord(first) && isWord(before):
		case !bracket && (unicode.IsDigit(before) || isWord(after)):
		default:
			return code
		}
	}
	return ""
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) }

// WithEmoji replaces Zalo's codes in a text by emoji. Links stay as they are.
func WithEmoji(text string) string { return replaceCodes(Text{Text: text}).Text }

// replaceCodes also moves the styles and mentions to where their words are then. Names in mentions stay as they are.
func replaceCodes(text Text) Text {
	if !strings.ContainsAny(text.Text, ":;-/_*8") {
		return text
	}
	type change struct{ at, before, after int } // in UTF-16
	var changes []change
	var out strings.Builder
	place, linkEnd := 0, 0
	for i := 0; i < len(text.Text); {
		if i >= linkEnd && (i == 0 || isSpace(rune(text.Text[i-1]))) {
			word := text.Text[i:]
			if end := strings.IndexFunc(word, unicode.IsSpace); end >= 0 {
				word = word[:end]
			}
			if strings.Contains(word, "://") || strings.HasPrefix(word, "www.") {
				linkEnd = i + len(word)
			}
		}
		inName := slices.ContainsFunc(text.Mentions, func(m model.Mention) bool { return place >= m.Pos && place < m.Pos+m.Len })
		if i >= linkEnd && !inName {
			if code := codeAt(text.Text, i); code != "" {
				emoji := pictures[code]
				out.WriteString(emoji)
				changes = append(changes, change{place, len(code), model.CountUTF16(emoji)})
				i, place = i+len(code), place+len(code)
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(text.Text[i:])
		out.WriteString(text.Text[i : i+size])
		i, place = i+size, place+model.CountUTF16(string(r))
	}
	if len(changes) == 0 {
		return text
	}
	// A style that begins or ends inside a code takes in the whole emoji.
	move := func(start, length int) (int, int) {
		from, to := start, start+length
		for _, c := range changes {
			switch {
			case c.at+c.before <= start:
				from += c.after - c.before
			case c.at < start:
				from += c.at - start
			}
			switch {
			case c.at+c.before <= start+length:
				to += c.after - c.before
			case c.at < start+length:
				to += c.at + c.after - start - length
			}
		}
		return from, to - from
	}
	moved := Text{Text: out.String(), Styles: slices.Clone(text.Styles), Mentions: slices.Clone(text.Mentions)}
	for i, s := range moved.Styles {
		moved.Styles[i].Start, moved.Styles[i].Len = move(s.Start, s.Len)
	}
	for i, m := range moved.Mentions {
		moved.Mentions[i].Pos, moved.Mentions[i].Len = move(m.Pos, m.Len)
	}
	return moved
}
