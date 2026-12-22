package gmail

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/html/charset"
)

const (
	// maxHTMLDepth bounds how deep htmlToText follows nested elements.
	maxHTMLDepth = 256
	// maxQuoteDepth bounds how many "> " a line gets, and how many lists it
	// is indented for.
	maxQuoteDepth = 10
)

// htmlToText renders an HTML email body as plain text: blocks on their own
// lines, list items with " * " or their number or letter and nested ones
// indented, quotes with "> ", links as
// "text [url]", and scripts, styles and the head left out. Text nested
// deeper than maxHTMLDepth becomes "...". Images are never fetched.
//
// It reads tokens rather than building a tree, so that no nesting is too
// deep to read.
func htmlToText(src string) string {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	r := htmlRenderer{open: map[string]int{}}
	z := html.NewTokenizer(strings.NewReader(src))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break // io.EOF: a strings.Reader has no other error
		}
		r.token(z, tt)
	}
	r.closeTo(0)
	return string(tidyLines(r.b))
}

// htmlCharset returns the charset that an HTML document names in a meta
// element, or "" when it names none or is UTF-8.
func htmlCharset(src []byte) string {
	// Text that is UTF-8 may name another charset by mistake. Only the escape
	// characters of iso-2022-jp, which is all ASCII, show that it is not.
	sevenBit := !bytes.ContainsFunc(src, func(r rune) bool { return r >= utf8.RuneSelf })
	if utf8.Valid(src) && !(sevenBit && bytes.Contains(src, []byte("\x1b"))) {
		return ""
	}
	if _, name, _ := charset.DetermineEncoding(src, ""); name != "utf-8" {
		return name
	}
	return ""
}

// tidyLines drops trailing spaces, runs of blank lines, and the blank lines
// around text.
func tidyLines(text []byte) []byte {
	text = trailingSpace.ReplaceAll(text, []byte("\n"))
	text = blankLines.ReplaceAll(text, []byte("\n\n"))
	return bytes.TrimLeft(bytes.TrimRight(text, " \t\n"), "\n")
}

var (
	trailingSpace = regexp.MustCompile(`[ \t]+\n`)
	blankLines    = regexp.MustCompile(`\n{3,}`)
	spaces        = regexp.MustCompile(`[ \t\r\n\f]+`)
)

// htmlRenderer writes the text of an HTML token stream.
type htmlRenderer struct {
	b      []byte
	stack  []openElement
	open   map[string]int // how many elements of each name are in stack
	skip   int            // how many open elements hide their content
	pre    int            // how many open elements keep their spaces
	bullet int            // the length of b after a list item's marker
	deep   bool           // whether "..." stands for the current too-deep run
}

type openElement struct {
	name  string
	a     atom.Atom
	href  string
	start int // where the element's text starts, in htmlRenderer.b
	// kind and value are the type and the start or value of a list or its
	// item: kind is "a", "A", "i" or "I" for letters or Roman numerals.
	kind   string
	value  *int
	next   int // the number of the next item, in a list
	marker int // the length of a list item's marker
}

// hidden are the elements whose content is not text to show.
var hidden = map[atom.Atom]bool{atom.Script: true, atom.Style: true, atom.Head: true, atom.Title: true, atom.Template: true, atom.Noscript: true}

// void are the elements that have no end tag.
var void = map[atom.Atom]bool{
	atom.Area: true, atom.Base: true, atom.Br: true, atom.Col: true, atom.Embed: true, atom.Hr: true, atom.Img: true,
	atom.Input: true, atom.Link: true, atom.Meta: true, atom.Source: true, atom.Track: true, atom.Wbr: true,
}

// blocks are the elements on their own lines, and how many line breaks set
// them apart: two leave a blank line.
var blocks = map[atom.Atom]int{
	atom.P: 2, atom.H1: 2, atom.H2: 2, atom.H3: 2, atom.H4: 2, atom.H5: 2, atom.H6: 2, atom.Blockquote: 2, atom.Pre: 2, atom.Table: 2, atom.Ul: 2, atom.Ol: 2,
	atom.Div: 1, atom.Tr: 1, atom.Section: 1, atom.Article: 1, atom.Header: 1, atom.Footer: 1, atom.Main: 1, atom.Nav: 1, atom.Aside: 1, atom.Form: 1,
	atom.Center: 1, atom.Address: 1, atom.Figure: 1, atom.Figcaption: 1, atom.Fieldset: 1, atom.Caption: 1, atom.Li: 1, atom.Dt: 1, atom.Dd: 1,
}

func (r *htmlRenderer) token(z *html.Tokenizer, tt html.TokenType) {
	switch tt {
	case html.TextToken:
		r.text(string(z.Text()))
	case html.StartTagToken, html.SelfClosingTagToken:
		tag, hasAttr := z.TagName()
		e := openElement{name: string(tag), a: atom.Lookup(tag)}
		var alt string
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			switch string(k) {
			case "href":
				e.href = strings.TrimSpace(string(v))
			case "type":
				e.kind = strings.TrimSpace(string(v))
			case "start", "value":
				if n, err := strconv.Atoi(strings.TrimSpace(string(v))); err == nil {
					e.value = &n
				}
			case "alt":
				alt = string(v)
			}
		}
		r.implyEnds(e.a)
		if void[e.a] {
			r.void(e.a, alt)
			return
		}
		r.start(e)
		// HTML ignores the slash of a self-closing tag. It counts here for
		// elements such as <p/> and <o:p/>, which would otherwise nest, but
		// not where content follows: a script, or <a href=https://x.dev/>.
		if tt == html.SelfClosingTagToken && !hidden[e.a] && e.href == "" {
			r.closeTo(len(r.stack) - 1)
		}
	case html.EndTagToken:
		tag, _ := z.TagName()
		if r.open[string(tag)] == 0 {
			if a := atom.Lookup(tag); a == atom.Br {
				r.void(a, "") // browsers read "</br>" as "<br>"
			}
			return
		}
		i := len(r.stack) - 1
		for r.stack[i].name != string(tag) {
			i--
		}
		r.closeTo(i)
	}
}

func (r *htmlRenderer) text(s string) {
	if strings.TrimSpace(s) != "" {
		r.closeHead()
	}
	if r.skip > 0 {
		return
	}
	if len(r.stack) > maxHTMLDepth {
		if !r.deep {
			r.b = append(r.b, "..."...)
			r.deep = true
		}
		return
	}
	r.deep = false
	if r.pre == 0 {
		s = spaces.ReplaceAllString(s, " ")
		if r.atLineStart() || bytes.HasSuffix(r.b, []byte(" ")) {
			s = strings.TrimLeft(s, " ")
		}
	}
	r.b = append(r.b, strings.ReplaceAll(s, "\r\n", "\n")...)
}

func (r *htmlRenderer) void(a atom.Atom, alt string) {
	if r.skip > 0 || len(r.stack) >= maxHTMLDepth {
		return
	}
	switch a {
	case atom.Br:
		r.b = append(r.b, '\n')
	case atom.Hr:
		r.breakLines(1)
		r.b = append(r.b, "---\n"...)
	case atom.Img:
		r.b = append(r.b, alt...)
	}
}

func (r *htmlRenderer) start(e openElement) {
	visible := r.skip == 0 && len(r.stack) < maxHTMLDepth
	if visible {
		r.breakLines(r.lineBreaks(e.a))
		switch e.a {
		case atom.Li:
			marker := r.marker(e)
			e.marker = len(marker)
			r.b = append(r.b, marker...)
			r.bullet = len(r.b)
		case atom.Td, atom.Th:
			if !r.atLineStart() {
				r.b = append(r.b, '\t')
			}
		}
	}
	if hidden[e.a] {
		r.skip++
	}
	if e.a == atom.Pre {
		r.pre++
	}
	e.start = len(r.b)
	e.next = 1
	if e.value != nil {
		e.next = *e.value
	}
	r.stack = append(r.stack, e)
	r.open[e.name]++
}

// marker counts the list item e and returns what it starts with.
func (r *htmlRenderer) marker(e openElement) string {
	for i := len(r.stack) - 1; i >= 0; i-- {
		switch list := &r.stack[i]; list.a {
		case atom.Ol:
			if e.value != nil {
				list.next = *e.value
			}
			list.next++
			return " " + listNumber(list.next-1, cmp.Or(e.kind, list.kind)) + ". "
		case atom.Ul:
			return " * "
		}
	}
	return " * "
}

// closeTo closes the elements above the first n.
func (r *htmlRenderer) closeTo(n int) {
	for len(r.stack) > n {
		e := r.stack[len(r.stack)-1]
		if r.skip == 0 && len(r.stack) <= maxHTMLDepth {
			r.end(e)
		}
		if hidden[e.a] {
			r.skip--
		}
		if e.a == atom.Pre {
			r.pre--
		}
		r.stack = r.stack[:len(r.stack)-1]
		r.open[e.name]--
	}
}

func (r *htmlRenderer) end(e openElement) {
	switch e.a {
	case atom.A:
		href := strings.TrimPrefix(e.href, "mailto:")
		text := bytes.TrimRight(r.b, " ")
		if href != "" && !strings.HasPrefix(href, "#") && !strings.HasPrefix(strings.ToLower(href), "javascript:") && !bytes.HasSuffix(text, []byte(href)) {
			r.b = r.b[:len(text)]
			if !r.atLineStart() {
				r.b = append(r.b, ' ')
			}
			r.b = append(r.b, "["+href+"]"...)
		}
	case atom.Li:
		r.indent(e)
	case atom.Blockquote:
		if r.open[e.name] > maxQuoteDepth {
			break
		}
		if quoted := tidyLines(r.b[e.start:]); len(quoted) > 0 {
			quoted = append([]byte("> "), bytes.ReplaceAll(quoted, []byte("\n"), []byte("\n> "))...)
			r.b = append(r.b[:e.start], quoted...)
		}
	}
	r.breakLines(r.lineBreaks(e.a))
}

// indent puts the lines of the list item e under the text of its first one,
// so that a nested list reads as part of the item.
func (r *htmlRenderer) indent(e openElement) {
	r.bullet = 0 // the next item starts on its own line, even after an empty one
	if r.open[e.name] > maxQuoteDepth {
		return
	}
	end := len(bytes.TrimRight(r.b, " \t\n"))
	if end <= e.start || !bytes.Contains(r.b[e.start:end], []byte("\n")) {
		return
	}
	breaks := bytes.Clone(r.b[end:])
	indented := bytes.ReplaceAll(r.b[e.start:end], []byte("\n"), []byte("\n"+strings.Repeat(" ", e.marker)))
	r.b = append(append(r.b[:e.start], indented...), breaks...)
}

// lineBreaks returns how many line breaks set an element apart. A list in a
// list item has no blank line around it.
func (r *htmlRenderer) lineBreaks(a atom.Atom) int {
	if (a == atom.Ul || a == atom.Ol) && r.open["li"] > 0 {
		return 1
	}
	return blocks[a]
}

// breakLines makes the text end with at least n line breaks, unless nothing
// is written yet or the text is at a list item's marker.
func (r *htmlRenderer) breakLines(n int) {
	if n == 0 || len(r.b) == 0 || len(r.b) == r.bullet {
		return
	}
	for i := 1; i <= n; i++ {
		if !bytes.HasSuffix(r.b, bytes.Repeat([]byte("\n"), i)) {
			r.b = append(r.b, '\n')
		}
	}
}

// listNumber writes the number n of a list item as the list's type attribute
// says: as letters, Roman numerals or, by default, digits.
func listNumber(n int, kind string) string {
	var s string
	switch kind {
	case "a", "A":
		for ; n > 0; n = (n - 1) / 26 {
			s = string(rune('a'+(n-1)%26)) + s
		}
	case "i", "I":
		for i := 0; n > 0 && n < 4000 && i < len(romanNumerals); {
			if n < romanNumerals[i].value {
				i++
				continue
			}
			s += romanNumerals[i].letters
			n -= romanNumerals[i].value
		}
	}
	switch {
	case s == "":
		return strconv.Itoa(n)
	case kind == "A" || kind == "I":
		return strings.ToUpper(s)
	}
	return s
}

var romanNumerals = []struct {
	value   int
	letters string
}{
	{1000, "m"}, {900, "cm"}, {500, "d"}, {400, "cd"}, {100, "c"}, {90, "xc"}, {50, "l"}, {40, "xl"}, {10, "x"}, {9, "ix"}, {5, "v"}, {4, "iv"}, {1, "i"},
}

func (r *htmlRenderer) atLineStart() bool {
	return len(r.b) == 0 || r.b[len(r.b)-1] == '\n' || len(r.b) == r.bullet
}

// implyEnds closes the elements whose end tag HTML lets authors leave out
// before an element a. Without it, unclosed paragraphs and list items
// would nest until they are too deep.
func (r *htmlRenderer) implyEnds(a atom.Atom) {
	switch a {
	case atom.Meta, atom.Link, atom.Title, atom.Style, atom.Script, atom.Base, atom.Noscript, atom.Template:
		return
	}
	r.closeHead()
	switch a {
	case atom.Li:
		r.closeWithin([]atom.Atom{atom.Li}, atom.Ul, atom.Ol, atom.Table)
	case atom.Dt, atom.Dd:
		r.closeWithin([]atom.Atom{atom.Dt, atom.Dd}, atom.Dl, atom.Table)
	case atom.Td, atom.Th:
		r.closeWithin([]atom.Atom{atom.Td, atom.Th}, atom.Tr, atom.Table)
	case atom.Tr, atom.Tbody, atom.Thead, atom.Tfoot:
		r.closeWithin([]atom.Atom{atom.Tr}, atom.Table)
	}
	if blocks[a] > 0 || a == atom.Hr {
		r.closeWithin([]atom.Atom{atom.P}, atom.Table, atom.Td, atom.Th, atom.Caption, atom.Button)
	}
}

// closeHead closes a head element that is open with nothing open in it.
func (r *htmlRenderer) closeHead() {
	if n := len(r.stack); n > 0 && r.stack[n-1].a == atom.Head {
		r.closeTo(n - 1)
	}
}

// closeWithin closes the innermost of the elements that is not outside one
// of scope. It leaves elements too deep to show alone, so that it never
// has many to look through.
func (r *htmlRenderer) closeWithin(elements []atom.Atom, scope ...atom.Atom) {
	if len(r.stack) > maxHTMLDepth {
		return
	}
	for i := len(r.stack) - 1; i >= 0 && !slices.Contains(scope, r.stack[i].a); i-- {
		if slices.Contains(elements, r.stack[i].a) {
			r.closeTo(i)
			return
		}
	}
}
