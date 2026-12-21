package gmail

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// maxHTMLDepth bounds how deep htmlToText follows nested elements.
const maxHTMLDepth = 256

// htmlToText renders an HTML email body as plain text: blocks on their own
// lines, list items with " * ", links as "text [url]", and scripts, styles
// and the head left out. Text nested deeper than maxHTMLDepth becomes
// "...". Images are never fetched.
//
// It reads tokens rather than building a tree, so that no nesting is too
// deep to read.
func htmlToText(src string) string {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	var r htmlRenderer
	z := html.NewTokenizer(strings.NewReader(src))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break // io.EOF: a strings.Reader has no other error
		}
		r.token(z, tt)
	}
	text := blankLines.ReplaceAllString(r.b.String(), "\n\n")
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

var (
	blankLines = regexp.MustCompile(`\n[ \t]*\n(?:[ \t]*\n)*`)
	spaces     = regexp.MustCompile(`[ \t\r\n\f]+`)
)

// htmlRenderer writes the text of an HTML token stream.
type htmlRenderer struct {
	b     strings.Builder
	stack []openElement
	skip  int  // how many open elements hide their content
	deep  bool // whether "..." stands for the current too-deep run
}

type openElement struct {
	a    atom.Atom
	href string
}

// hidden are the elements whose content is not text to show.
var hidden = map[atom.Atom]bool{atom.Script: true, atom.Style: true, atom.Head: true, atom.Title: true, atom.Template: true, atom.Noscript: true}

// void are the elements that have no end tag.
var void = map[atom.Atom]bool{
	atom.Area: true, atom.Base: true, atom.Br: true, atom.Col: true, atom.Embed: true, atom.Hr: true, atom.Img: true,
	atom.Input: true, atom.Link: true, atom.Meta: true, atom.Source: true, atom.Track: true, atom.Wbr: true,
}

func (r *htmlRenderer) token(z *html.Tokenizer, tt html.TokenType) {
	switch tt {
	case html.TextToken:
		if r.skip > 0 {
			return
		}
		if len(r.stack) > maxHTMLDepth {
			if !r.deep {
				r.b.WriteString("...")
				r.deep = true
			}
			return
		}
		r.deep = false
		text := spaces.ReplaceAllString(html.UnescapeString(string(z.Text())), " ")
		if r.atLineStart() {
			text = strings.TrimLeft(text, " ")
		}
		r.b.WriteString(text)
	case html.StartTagToken, html.SelfClosingTagToken:
		name, hasAttr := z.TagName()
		a := atom.Lookup(name)
		attrs := map[string]string{}
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			attrs[string(k)] = string(v)
		}
		if void[a] || tt == html.SelfClosingTagToken {
			r.void(a, attrs)
			return
		}
		r.stack = append(r.stack, openElement{a: a, href: attrs["href"]})
		if hidden[a] {
			r.skip++
		}
		if r.skip == 0 && len(r.stack) <= maxHTMLDepth {
			r.start(a)
		}
	case html.EndTagToken:
		name, _ := z.TagName()
		a := atom.Lookup(name)
		for i := len(r.stack) - 1; i >= 0; i-- {
			if r.stack[i].a != a {
				continue
			}
			for len(r.stack) > i {
				e := r.stack[len(r.stack)-1]
				if r.skip == 0 && len(r.stack) <= maxHTMLDepth {
					r.end(e)
				}
				if hidden[e.a] {
					r.skip--
				}
				r.stack = r.stack[:len(r.stack)-1]
			}
			return
		}
	}
}

func (r *htmlRenderer) void(a atom.Atom, attrs map[string]string) {
	if r.skip > 0 || len(r.stack) >= maxHTMLDepth {
		return
	}
	switch a {
	case atom.Br:
		r.b.WriteString("\n")
	case atom.Hr:
		r.b.WriteString("\n---\n")
	case atom.Img:
		r.b.WriteString(attrs["alt"])
	}
}

func (r *htmlRenderer) start(a atom.Atom) {
	switch a {
	case atom.Li:
		if !r.atLineStart() {
			r.b.WriteString("\n")
		}
		r.b.WriteString(" * ")
	case atom.Td, atom.Th:
		if !r.atLineStart() {
			r.b.WriteString("\t")
		}
	}
}

func (r *htmlRenderer) end(e openElement) {
	switch e.a {
	case atom.A:
		href := e.href
		if href != "" && !strings.HasPrefix(href, "#") && !strings.HasPrefix(strings.ToLower(href), "javascript:") && !strings.HasSuffix(r.b.String(), href) {
			r.b.WriteString(" [" + href + "]")
		}
	case atom.P, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Blockquote, atom.Pre, atom.Table, atom.Ul, atom.Ol:
		r.b.WriteString("\n\n")
	case atom.Div, atom.Tr, atom.Section, atom.Article, atom.Header, atom.Footer, atom.Li:
		r.b.WriteString("\n")
	}
}

func (r *htmlRenderer) atLineStart() bool {
	return r.b.Len() == 0 || strings.HasSuffix(r.b.String(), "\n") || strings.HasSuffix(r.b.String(), " * ")
}
