package msgconv

import (
	"strconv"
	"strings"

	"github.com/panoti/zca-go/model"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// AllName is what Zalo's own apps write for a message to everyone in a group.
const AllName = "@All"

// Person finds the Zalo user behind a Matrix ID. ok is false if there is none.
type Person func(id.UserID) (uid model.ID, name string, ok bool)

// ToZalo converts a text. Mentions stay plain text in a chat with one person, where Zalo has none.
func ToZalo(content *event.MessageEventContent, person Person) Text {
	w := &writer{person: person, everyone: content.Mentions != nil && content.Mentions.Room, atLineStart: true}
	if content.Format == event.FormatHTML && content.FormattedBody != "" {
		body := &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
		if nodes, err := html.ParseFragment(strings.NewReader(content.FormattedBody), body); err == nil {
			for _, n := range nodes {
				w.node(n)
			}
			if w.length > 0 {
				return Text{Text: w.text.String(), Styles: w.styles, Mentions: w.mentions}
			}
		}
	}
	w.write(content.Body)
	return Text{Text: w.text.String(), Styles: w.styles, Mentions: w.mentions}
}

type writer struct {
	person   Person
	everyone bool

	text     strings.Builder
	length   int // in UTF-16
	styles   []model.Style
	mentions []model.Mention

	newlines    int // to write before the next text
	atLineStart bool
	prefix      string // of every line, in quotes
	pre         bool
	lists       []int // the next number of each open list, 0 for one without numbers
}

func (w *writer) raw(s string) {
	w.text.WriteString(s)
	w.length += model.CountUTF16(s)
}

// flush writes the pending line breaks.
func (w *writer) flush() {
	if w.length > 0 {
		for range w.newlines {
			w.raw("\n")
			w.atLineStart = true
		}
	}
	w.newlines = 0
	if w.atLineStart {
		w.raw(w.prefix)
		w.atLineStart = false
	}
}

func (w *writer) write(s string) {
	if s == "" {
		return
	}
	w.flush()
	if w.everyone {
		if before, after, found := strings.Cut(s, "@room"); found {
			w.everyone = false
			w.raw(before)
			w.mention(model.MentionAll, AllName)
			w.raw(after)
			return
		}
	}
	w.raw(s)
}

func (w *writer) mention(uid model.ID, name string) {
	w.flush()
	w.mentions = append(w.mentions, model.Mention{Pos: w.length, UID: uid, Len: model.CountUTF16(name)})
	w.raw(name)
}

func (w *writer) children(n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.node(c)
	}
}

func (w *writer) block(lines int, inside func()) {
	w.newlines = max(w.newlines, lines)
	inside()
	w.newlines = max(w.newlines, lines)
}

func (w *writer) styled(style model.TextStyle, n *html.Node) {
	w.flush()
	start := w.length
	w.children(n)
	if w.length > start {
		w.styles = append(w.styles, model.Style{Start: start, Len: w.length - start, St: style})
	}
}

func (w *writer) node(n *html.Node) {
	if n.Type == html.TextNode {
		w.textNode(n.Data)
		return
	}
	if n.Type != html.ElementNode {
		return
	}
	switch n.DataAtom {
	case atom.Strong, atom.B:
		w.styled(model.StyleBold, n)
	case atom.Em, atom.I:
		w.styled(model.StyleItalic, n)
	case atom.U, atom.Ins:
		w.styled(model.StyleUnderline, n)
	case atom.Del, atom.S, atom.Strike:
		w.styled(model.StyleStrikeThrough, n)
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		w.block(2, func() { w.styled(model.StyleBold, n) })
	case atom.Br:
		w.newlines++
	case atom.P:
		lines := 2
		if n.Parent != nil && n.Parent.DataAtom == atom.Li {
			lines = 1
		}
		w.block(lines, func() { w.children(n) })
	case atom.Div, atom.Tr:
		w.block(1, func() { w.children(n) })
	case atom.Hr:
		w.block(1, func() { w.write("———") })
	case atom.Pre:
		w.block(1, func() {
			before := w.pre
			w.pre = true
			w.children(n)
			w.pre = before
		})
	case atom.Blockquote:
		w.block(1, func() {
			before := w.prefix
			w.prefix += "> "
			w.children(n)
			w.prefix = before
		})
		w.newlines = max(w.newlines, 1)
	case atom.Ul, atom.Ol:
		first := 0
		if n.DataAtom == atom.Ol {
			first = 1
			if start, err := strconv.Atoi(attribute(n, "start")); err == nil {
				first = start
			}
		}
		w.lists = append(w.lists, first)
		w.block(1, func() { w.children(n) })
		w.lists = w.lists[:len(w.lists)-1]
	case atom.Li:
		w.block(1, func() { w.item(n) })
	case atom.A:
		w.link(n)
	case atom.Img:
		w.write(attribute(n, "alt"))
	case atom.Script, atom.Style, atom.Head, atom.Title:
	default:
		if n.Data != "mx-reply" {
			w.children(n)
		}
	}
}

func (w *writer) item(n *html.Node) {
	mark := "• "
	if depth := len(w.lists); depth > 0 {
		if number := w.lists[depth-1]; number > 0 {
			mark = strconv.Itoa(number) + ". "
			w.lists[depth-1]++
		}
		mark = strings.Repeat("  ", depth-1) + mark
	}
	w.write(mark)
	w.newlines = 0
	// The text follows the mark, also when the client puts it into a paragraph of its own.
	first := true
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if first && c.Type == html.ElementNode && c.DataAtom == atom.P {
			w.children(c)
			w.newlines = max(w.newlines, 1)
		} else {
			w.node(c)
		}
		if c.Type != html.TextNode || strings.TrimSpace(c.Data) != "" {
			first = false
		}
	}
}

func (w *writer) textNode(s string) {
	if w.pre {
		s = strings.TrimSuffix(s, "\n")
		for i, line := range strings.Split(s, "\n") {
			if i > 0 {
				w.newlines++
			}
			w.write(line)
		}
		return
	}
	// In HTML any run of spaces and line breaks is one space, and none at the start of a line.
	folded := strings.Join(strings.FieldsFunc(s, isSpace), " ")
	if folded == "" {
		if s != "" && w.length > 0 && w.newlines == 0 && !w.atLineStart {
			w.write(" ")
		}
		return
	}
	lineStart := w.length == 0 || w.newlines > 0
	if isSpace(rune(s[0])) && !lineStart {
		folded = " " + folded
	}
	if isSpace(rune(s[len(s)-1])) {
		folded += " "
	}
	w.write(folded)
}

func isSpace(r rune) bool { return r == ' ' || r == '\n' || r == '\t' || r == '\r' }

func (w *writer) link(n *html.Node) {
	address := attribute(n, "href")
	inside := strings.TrimSpace(plainText(n))
	if uri, err := id.ParseMatrixURIOrMatrixToURL(address); err == nil && uri != nil {
		if user := uri.UserID(); user != "" {
			if uid, name, ok := w.person(user); ok {
				w.mention(uid, "@"+strings.TrimPrefix(name, "@"))
				return
			}
		}
		w.children(n)
		return
	}
	w.children(n)
	if address == "" || bare(address) == bare(inside) {
		return
	}
	if inside == "" {
		w.write(address)
		return
	}
	w.write(" (" + address + ")")
}

// bare is an address the way people write it.
func bare(address string) string {
	for _, scheme := range []string{"https://", "http://", "mailto:"} {
		address = strings.TrimPrefix(address, scheme)
	}
	return strings.TrimSuffix(address, "/")
}

func attribute(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

func plainText(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var out strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		out.WriteString(plainText(c))
	}
	return out.String()
}
