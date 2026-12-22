// Package wamarkup converts between Markdown and WhatsApp's own markup, for
// the adapters that reach WhatsApp through Meta and through Twilio.
//
// WhatsApp formatting is Markdown-like with its own markers:
//
//	*bold*  _italic_  ~strikethrough~  ```monospace```
//
// It has no headings, rules, tables or links, and no escape syntax: text stays
// literal unless it would turn into formatting.
package wamarkup

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/internal/codefence"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/internal/textsplit"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// maxParseLength is the longest incoming text read as Markdown; longer text
// is kept as one plain text node.
const maxParseLength = 16 << 10

// Parse reads the text of an incoming WhatsApp message as a Markdown
// tree: *bold* becomes strong and ~strike~ becomes deleted text, and code
// fences are moved onto their own lines so the first line of code is kept.
func Parse(text string) *markdown.Root {
	if len(text) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(text)))
	}
	return markdown.Parse(ToMarkdown(text))
}

// ToMarkdown converts WhatsApp markup to standard Markdown.
func ToMarkdown(text string) string {
	return codefence.Normalize(text, func(s string) string {
		s = replaceMarkers(s, '*', "**", `\*`)
		return replaceMarkers(s, '~', "~~", `\~`)
	})
}

// PlainText returns the text of a WhatsApp message without the markers that
// WhatsApp formats it with. Everything else is kept, such as the numbers of a
// list or a "#", which a Markdown reading would take for formatting.
func PlainText(text string) string {
	parts := strings.Split(text, fence)
	var b strings.Builder
	for i, part := range parts {
		switch {
		case i%2 == 1 && i < len(parts)-1:
			b.WriteString(part) // between two fences: code
			continue
		case i%2 == 1:
			b.WriteString(fence) // a fence that is never closed
		}
		for _, marker := range []byte("*_~") {
			part = replaceMarkers(part, marker, "", string(marker))
		}
		b.WriteString(replaceInlineCode(part))
	}
	return b.String()
}

// Literal returns Markdown for the texts of WhatsApp messages as WhatsApp
// shows them, code of several lines as code and the rest as PlainText. Unlike
// Parse, it takes no "#" for a heading and no number for that of a list.
func Literal(texts ...string) string {
	root := &markdown.Root{}
	addText := func(s string) {
		root.Children = append(root.Children, plaintext.Parse(strings.TrimSpace(PlainText(s))).Children...)
	}
	for _, text := range texts {
		parts := strings.Split(text, fence)
		prose := parts[0]
		for i := 1; i < len(parts); i += 2 {
			switch {
			case i+1 == len(parts):
				prose += fence + parts[i] // a fence that is never closed
			case strings.Contains(parts[i], "\n"):
				addText(prose)
				root.Children = append(root.Children, markdown.CodeBlock(strings.Trim(parts[i], "\n"), ""))
				prose = parts[i+1]
			default:
				prose += fence + parts[i] + fence + parts[i+1]
			}
		}
		addText(prose)
	}
	return strings.TrimSpace(markdown.String(root))
}

// Render renders a Markdown tree as WhatsApp markup. Headings
// become bold lines, rules a line of "━━━" and tables monospace blocks. A code
// block loses its language, which WhatsApp would show as code, and formatting
// that touches a letter or digit, as in **un**do, loses its markers, which
// WhatsApp would show as they are. Links
// and images, which WhatsApp has no markup for, are written "label (url)".
func Render(root *markdown.Root) string {
	return strings.TrimSpace(markdown.String(root, markdown.StringifyOptions{
		Bullet:   '-',
		Emphasis: '_',
		Handlers: handlers,
	}))
}

// Split splits WhatsApp markup into pieces of at most limit UTF-16 code
// units, as textsplit.UTF16 does. A code block that a cut falls in, such as a
// long table, is closed in one piece and opened again in the next.
func Split(text string, limit int) []string {
	if !strings.Contains(text, fence) || utf16.Len(text) <= limit {
		return textsplit.UTF16(text, limit)
	}
	const opening, closing = fence + "\n", "\n" + fence
	var out []string
	total, seen := strings.Count(text, fence), 0
	open := false // whether the cut before the piece falls in a code block
	for _, piece := range textsplit.UTF16(text, limit-len(opening)-len(closing)) {
		inBlock := open
		seen += strings.Count(piece, fence)
		open = seen%2 == 1 && seen < total // a fence that is never closed opens nothing
		if inBlock {
			if rest, ok := strings.CutPrefix(piece, fence); ok {
				piece = strings.TrimSpace(rest) // the block ended at the cut
			} else {
				piece = opening + piece
			}
		}
		if open {
			if rest, ok := strings.CutSuffix(piece, fence); ok {
				piece = strings.TrimSpace(rest) // the block starts at the cut
			} else {
				piece += closing
			}
		}
		if piece != "" {
			out = append(out, piece)
		}
	}
	return out
}

// Escape escapes the markers in value that WhatsApp would read as inline
// formatting, given the characters before and after it ("\n" at the end of a
// line). WhatsApp has no escape syntax and shows the backslash, so markers
// that format nothing, as in snake_case, are left alone.
func Escape(value, before, after string) string {
	ctxBefore, ctxAfter := boundary(before), boundary(after)
	for _, m := range inlineMarkers {
		marker := string(m)
		touches := (strings.HasPrefix(value, marker) && isMarker(before)) ||
			(strings.HasSuffix(value, marker) && isMarker(after))
		if touches || (strings.Contains(value, marker) && formsPair(ctxBefore+value+ctxAfter, byte(m))) {
			value = escapeOutsideURLs(value, byte(m))
		}
	}
	return value
}

// Wrap puts marker around each line of s: WhatsApp formats no span of several
// lines, and shows its markers.
func Wrap(s, marker string) string {
	if !strings.Contains(s, "\n") {
		return marker + s + marker
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if text := strings.TrimSpace(line); text != "" {
			lines[i] = marker + text + marker
		}
	}
	return strings.Join(lines, "\n")
}

const fence = "```"

var handlers = map[string]func(*markdown.Writer, markdown.Node) string{
	"paragraph": func(w *markdown.Writer, n markdown.Node) string {
		return inline(w, markdown.Children(n), "\n", "\n")
	},
	"heading": func(w *markdown.Writer, n markdown.Node) string {
		// A bold line; bold inside the heading is flattened to avoid "***".
		var children []markdown.Node
		for _, c := range markdown.Children(n) {
			if s, ok := c.(*markdown.Strong); ok {
				children = append(children, s.Children...)
			} else {
				children = append(children, c)
			}
		}
		return w.Node(markdown.P(markdown.B(children...)))
	},
	"thematicBreak": func(*markdown.Writer, markdown.Node) string { return "━━━" },
	"table": func(w *markdown.Writer, n markdown.Node) string {
		return codeBlock(markdown.TableASCII(n.(*markdown.Table)))
	},
	"code":     func(_ *markdown.Writer, n markdown.Node) string { return codeBlock(n.(*markdown.Code).Value) },
	"strong":   wrap("*"),
	"emphasis": wrap("_"),
	"delete":   wrap("~"),
	"break":    func(*markdown.Writer, markdown.Node) string { return "\n" },
	"link": func(w *markdown.Writer, n markdown.Node) string {
		url, label := n.(*markdown.Link).URL, markdown.PlainText(n)
		if text := markdown.LinkText(label, url); text == url || text == label {
			return text // a bare address, or one that cannot be opened
		}
		return markdown.LinkText(inline(w, markdown.Children(n), " ", " "), url)
	},
	"image": func(_ *markdown.Writer, n markdown.Node) string {
		img := n.(*markdown.Image)
		return markdown.LinkText(img.Alt, img.URL)
	},
}

// wrap returns the handler of a formatting node written between two
// markers.
func wrap(marker string) func(*markdown.Writer, markdown.Node) string {
	return func(w *markdown.Writer, n markdown.Node) string {
		return Wrap(inline(w, markdown.Children(n), marker, marker), marker)
	}
}

func codeBlock(text string) string { return fence + "\n" + text + "\n" + fence }

// inline writes inline nodes that sit between the text before and after.
// Text is escaped knowing the characters next to it, so it is rendered
// after its siblings.
func inline(w *markdown.Writer, nodes []markdown.Node, before, after string) string {
	nodes = dropInWordFormatting(w, nodes, before, after)
	out := make([]string, len(nodes))
	for i, n := range nodes {
		if _, ok := n.(*markdown.Text); !ok {
			out[i] = w.Node(n)
		}
	}
	for i, n := range nodes {
		t, ok := n.(*markdown.Text)
		if !ok {
			continue
		}
		prev := before
		if i > 0 {
			prev = out[i-1]
		}
		next := after
		if i+1 < len(nodes) {
			next = out[i+1]
			if nt, ok := nodes[i+1].(*markdown.Text); ok {
				next = nt.Value
			}
		}
		out[i] = escapeText(t.Value, lastRune(prev), firstRune(next))
	}
	return strings.Join(out, "")
}

// dropInWordFormatting replaces each formatting node of nodes that touches a
// letter or digit outside it by its children: WhatsApp formats whole words
// only.
func dropInWordFormatting(w *markdown.Writer, nodes []markdown.Node, before, after string) []markdown.Node {
	dropped := make([]bool, len(nodes))
	// edge returns the text a neighbour shows next to a node.
	edge := func(i int) string {
		switch {
		case i < 0:
			return before
		case i == len(nodes):
			return after
		case isFormatting(nodes[i]) && !dropped[i]:
			return "*" // a marker, whichever it is
		}
		if dropped[i] || nodes[i].Kind() == "text" {
			return markdown.PlainText(nodes[i])
		}
		return w.Node(nodes[i]) // such as code, in backticks, or a link, ending in ")"
	}
	drop := func(i int) {
		if isFormatting(nodes[i]) && (isWord(lastRune(edge(i-1))) || isWord(firstRune(edge(i+1)))) {
			dropped[i] = true
		}
	}
	// A node that loses its markers can touch the next one on either side.
	for i := range nodes {
		drop(i)
	}
	for i := range slices.Backward(nodes) {
		drop(i)
	}
	if !slices.Contains(dropped, true) {
		return nodes
	}
	var out []markdown.Node
	for i, n := range nodes {
		if dropped[i] {
			out = append(out, dropInWordFormatting(w, markdown.Children(n), edge(i-1), edge(i+1))...)
		} else {
			out = append(out, n)
		}
	}
	return out
}

func isFormatting(n markdown.Node) bool {
	switch n.(type) {
	case *markdown.Strong, *markdown.Emphasis, *markdown.Delete:
		return true
	}
	return false
}

const inlineMarkers = "*_~`"

// escapeText escapes the characters of value that WhatsApp would otherwise
// read as formatting, given the characters before and after it.
func escapeText(value, before, after string) string {
	return escapeBlockStarts(Escape(value, before, after), before)
}

func escapeOutsideURLs(s string, marker byte) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if end := urlEnd(s, i); end > i {
			b.WriteString(s[i:end])
			i = end - 1
			continue
		}
		if s[i] == marker {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// formsPair reports whether s holds marker…marker that WhatsApp would
// format: an opening marker at the start of a line or after a character that
// is not a letter or digit, followed by a non-space, and a closing marker on
// the same line after a non-space and not followed by a letter or digit.
func formsPair(s string, marker byte) bool {
	for i := 0; i < len(s); i++ {
		if end := urlEnd(s, i); end > i {
			i = end - 1
			continue
		}
		if s[i] != marker || (i > 0 && s[i-1] != '\n' && isWordRuneBefore(s, i)) {
			continue
		}
		if i+1 >= len(s) || isSpaceByte(s[i+1]) {
			continue
		}
		for j := max(i+2, urlEnd(s, i+1)); j < len(s) && s[j] != '\n'; j++ {
			if end := urlEnd(s, j); end > j {
				j = end - 1
				continue
			}
			if s[j] == marker && !isSpaceByte(s[j-1]) && !isWordRuneAt(s, j+1) {
				return true
			}
		}
	}
	return false
}

// escapeBlockStarts escapes "> ", "* ", "- " and "1. " at the start of a
// line, where WhatsApp would show a quote or a list. At the very start of
// value that is only a line start when before is a newline.
func escapeBlockStarts(value, before string) string {
	var b strings.Builder
	lineStart := 0
	for {
		line := value[lineStart:]
		atStart := lineStart > 0 || before == "\n"
		if atStart {
			if len(line) >= 2 && strings.ContainsRune(">*-", rune(line[0])) && line[1] == ' ' {
				b.WriteString(`\`)
			} else if d := leadingDigits(line); d > 0 && len(line) > d+1 && line[d] == '.' && line[d+1] == ' ' {
				b.WriteString(line[:d])
				b.WriteString(`\`)
				line = line[d:]
				lineStart += d
			}
		}
		nl := strings.IndexByte(line, '\n')
		if nl == -1 {
			b.WriteString(line)
			return b.String()
		}
		b.WriteString(line[:nl+1])
		lineStart += nl + 1
	}
}

// replaceMarkers replaces the markers around each span that WhatsApp formats,
// such as *bold*, by span. A single marker inside a word, as in 2*3*4, formats
// nothing on WhatsApp and is replaced by inWord. Doubled markers and inline
// code are left alone.
func replaceMarkers(s string, marker byte, span, inWord string) string {
	var b strings.Builder
	last := 0
	replace := func(i int, with string) {
		b.WriteString(s[last:i])
		b.WriteString(with)
		last = i + 1
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			if end := codefence.InlineCodeEnd(s, i); end != -1 {
				i = end - 1
			}
			continue
		}
		if end := urlEnd(s, i); end > i {
			i = end - 1
			continue
		}
		if !isSingle(s, i, marker) {
			continue
		}
		if closing := closingMarker(s, i, marker); closing != -1 {
			replace(i, span)
			replace(closing, span)
			i = closing
		} else if isWordRuneBefore(s, i) && isWordRuneAt(s, i+1) {
			replace(i, inWord)
		}
	}
	return b.String() + s[last:]
}

// replaceInlineCode removes the backticks around inline code.
func replaceInlineCode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			if end := codefence.InlineCodeEnd(s, i); end > i+2 {
				b.WriteString(s[i+1 : end-1])
				i = end - 1
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// closingMarker returns the offset of the marker that closes the span opened
// at i, or -1 when WhatsApp formats no span there.
func closingMarker(s string, i int, marker byte) int {
	if isWordRuneBefore(s, i) || i+1 >= len(s) || isSpaceByte(s[i+1]) {
		return -1
	}
	for j := i + 1; j < len(s) && s[j] != '\n'; j++ {
		if s[j] == '`' {
			if end := codefence.InlineCodeEnd(s, j); end != -1 {
				j = end - 1 // markers in code format nothing
			}
			continue
		}
		if end := urlEnd(s, j); end > j {
			j = end - 1
			continue
		}
		if s[j] != marker {
			continue
		}
		if !isSingle(s, j, marker) {
			return -1
		}
		if !isSpaceByte(s[j-1]) && !isWordRuneAt(s, j+1) {
			return j
		}
	}
	return -1
}

// urlEnd returns the end of the web address that starts at i, or i when none
// does. Markers in an address are part of it, but those that end it, as in
// *https://x.dev*, are not.
func urlEnd(s string, i int) int {
	if s[i]|0x20 != 'h' || isWordRuneBefore(s, i) {
		return i
	}
	scheme, _, ok := strings.Cut(s[i:min(len(s), i+len("https://"))], "://")
	if !ok || (!strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https")) {
		return i
	}
	address := s[i:]
	if end := strings.IndexAny(address, " \t\r\n`<>\""); end != -1 {
		address = address[:end]
	}
	return i + len(strings.TrimRight(address, "*_~.,;:!?'()[]"))
}

// isSingle reports whether s[i] is a marker that touches no other.
func isSingle(s string, i int, marker byte) bool {
	return s[i] == marker && (i == 0 || s[i-1] != marker) && (i+1 == len(s) || s[i+1] != marker)
}

// boundary returns the context character c stands for in formsPair: the
// markers around a text belong to formatting nodes, so they count as space.
func boundary(c string) string {
	if isMarker(c) {
		return " "
	}
	return c
}

func isWord(c string) bool { return isWordRuneAt(c, 0) }

func isMarker(c string) bool { return len(c) == 1 && strings.Contains(inlineMarkers, c) }

func isWordRuneBefore(s string, i int) bool {
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func isWordRuneAt(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func leadingDigits(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

func firstRune(s string) string {
	_, size := utf8.DecodeRuneInString(s)
	return s[:size]
}

func lastRune(s string) string {
	_, size := utf8.DecodeLastRuneInString(s)
	return s[len(s)-size:]
}
