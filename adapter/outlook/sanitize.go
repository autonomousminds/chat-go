package outlook

import (
	"cmp"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// sanitize returns body, which holds HTML that someone wrote, as well-formed
// HTML that only formats text. A picture has to be an attached one; any other
// becomes a link.
func (r *renderer) sanitize(body string) (string, error) {
	nodes, err := html.ParseFragment(strings.NewReader(body), &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div})
	if err != nil {
		return "", err
	}
	var s strings.Builder
	for _, n := range nodes {
		for _, clean := range r.clean(n) {
			if err := html.Render(&s, clean); err != nil {
				return "", err
			}
		}
	}
	return s.String(), nil
}

// clean returns what may stay of n: a copy, what is inside it, or nothing.
func (r *renderer) clean(n *html.Node) []*html.Node {
	if n.Type == html.TextNode {
		return []*html.Node{{Type: html.TextNode, Data: n.Data}}
	}
	if n.Type != html.ElementNode || n.Namespace != "" || droppedTags[n.DataAtom] {
		return nil
	}
	if n.DataAtom == atom.Img {
		return r.cleanImage(n)
	}
	var children []*html.Node
	for c := range n.ChildNodes() {
		children = append(children, r.clean(c)...)
	}
	if !keptTags[n.DataAtom] {
		return children
	}
	out := &html.Node{Type: html.ElementNode, Data: n.Data, DataAtom: n.DataAtom, Attr: cleanAttributes(n.Attr)}
	for _, c := range children {
		out.AppendChild(c)
	}
	return []*html.Node{out}
}

func (r *renderer) cleanImage(n *html.Node) []*html.Node {
	src, alt := attribute(n, "src"), attribute(n, "alt")
	id, isOwn := strings.CutPrefix(src, "cid:")
	if !isOwn || !r.shown[id] { // not one that renderInline wrote
		id = r.picture(src)
	}
	if id != "" {
		attrs := slices.DeleteFunc(cleanAttributes(n.Attr), func(a html.Attribute) bool { return a.Key == "src" })
		attrs = append(attrs, html.Attribute{Key: "src", Val: "cid:" + id})
		return []*html.Node{{Type: html.ElementNode, Data: "img", DataAtom: atom.Img, Attr: attrs}}
	}
	text := &html.Node{Type: html.TextNode, Data: alt}
	if !mayLink(src) {
		return []*html.Node{text}
	}
	text.Data = cmp.Or(alt, src)
	for parent := range n.Ancestors() {
		if parent.DataAtom == atom.A { // links don't nest
			return []*html.Node{text}
		}
	}
	link := &html.Node{Type: html.ElementNode, Data: "a", DataAtom: atom.A, Attr: []html.Attribute{{Key: "href", Val: src}}}
	link.AppendChild(text)
	return []*html.Node{link}
}

func attribute(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func cleanAttributes(attrs []html.Attribute) []html.Attribute {
	var out []html.Attribute
	for _, a := range attrs {
		switch {
		case a.Key == "style":
			a.Val = cleanStyle(a.Val)
			if a.Val == "" {
				continue
			}
		case a.Key == "href":
			if !mayLink(a.Val) {
				continue
			}
		case !slices.Contains(keptAttributes, a.Key):
			continue
		}
		out = append(out, html.Attribute{Key: a.Key, Val: a.Val})
	}
	return out
}

// cleanStyle keeps the declarations that format text and load nothing.
func cleanStyle(style string) string {
	var out []string
	for declaration := range strings.SplitSeq(style, ";") {
		name, value, _ := strings.Cut(declaration, ":")
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		family, _, _ := strings.Cut(name, "-")
		if value == "" || !slices.Contains(keptStyles, name) && !slices.Contains(keptStyles, family+"-*") {
			continue
		}
		// A backslash or comment could hide a url().
		if lower := strings.ToLower(value); strings.Contains(lower, "url(") || strings.Contains(lower, "expression(") || strings.ContainsAny(value, `\@<>`) || strings.Contains(value, "/*") {
			continue
		}
		out = append(out, name+":"+value)
	}
	return strings.Join(out, ";")
}

var keptTags = tagSet(atom.A, atom.B, atom.Blockquote, atom.Br, atom.Caption, atom.Center, atom.Code, atom.Col, atom.Colgroup,
	atom.Div, atom.Em, atom.Font, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Hr, atom.I, atom.Li, atom.Mark,
	atom.Ol, atom.P, atom.Pre, atom.S, atom.Small, atom.Span, atom.Strong, atom.Sub, atom.Sup, atom.Table, atom.Tbody, atom.Td,
	atom.Tfoot, atom.Th, atom.Thead, atom.Tr, atom.U, atom.Ul)

// droppedTags are left out with what is inside them. Of other tags that are not
// kept, the content stays.
var droppedTags = tagSet(atom.Script, atom.Style, atom.Head, atom.Title, atom.Iframe, atom.Object, atom.Embed, atom.Template,
	atom.Noscript, atom.Textarea, atom.Select, atom.Audio, atom.Video, atom.Canvas)

var keptAttributes = []string{"align", "alt", "bgcolor", "border", "cellpadding", "cellspacing", "color", "colspan", "dir", "height",
	"lang", "rowspan", "size", "start", "title", "valign", "width"}

// keptStyles are names of styles, or families of them.
var keptStyles = []string{"background", "background-color", "border", "border-*", "color", "display", "font", "font-*", "height",
	"letter-spacing", "line-height", "list-*", "margin", "margin-*", "max-width", "min-width", "padding", "padding-*", "table-layout",
	"text-*", "vertical-align", "white-space", "width"}

func tagSet(tags ...atom.Atom) map[atom.Atom]bool {
	set := make(map[atom.Atom]bool, len(tags))
	for _, t := range tags {
		set[t] = true
	}
	return set
}
