package gmail

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	// maxHTMLDepth bounds how deep htmlToText follows nested elements.
	maxHTMLDepth = 256
	// maxQuoteDepth bounds how many "> " a line gets.
	maxQuoteDepth = 10
)

// htmlToText renders an HTML email body as plain text: blocks on their own
// lines, list items with " * " or their number, quotes with "> ", links as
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
	items int // the list items seen, in a list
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
		r.breakLines(blocks[e.a])
		switch e.a {
		case atom.Li:
			r.b = append(r.b, r.marker()...)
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
	r.stack = append(r.stack, e)
	r.open[e.name]++
}

// marker counts a list item and returns what it starts with.
func (r *htmlRenderer) marker() string {
	for i := len(r.stack) - 1; i >= 0; i-- {
		switch list := &r.stack[i]; list.a {
		case atom.Ol:
			list.items++
			return " " + strconv.Itoa(list.items) + ". "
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
		if href != "" && !strings.HasPrefix(href, "#") && !strings.HasPrefix(strings.ToLower(href), "javascript:") && !bytes.HasSuffix(r.b, []byte(href)) {
			r.b = append(r.b, " ["+href+"]"...)
		}
	case atom.Blockquote:
		if r.open[e.name] > maxQuoteDepth {
			break
		}
		if quoted := tidyLines(r.b[e.start:]); len(quoted) > 0 {
			quoted = append([]byte("> "), bytes.ReplaceAll(quoted, []byte("\n"), []byte("\n> "))...)
			r.b = append(r.b[:e.start], quoted...)
		}
	}
	r.breakLines(blocks[e.a])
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
