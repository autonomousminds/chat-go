package markdown

import (
	"bytes"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// gfm parses CommonMark with the GitHub extensions that chat platforms
// commonly speak: tables, strikethrough, task lists and bare-URL autolinks.
var gfm = goldmark.New(
	goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.TaskList, extension.Linkify),
	goldmark.WithParserOptions(parser.WithAttribute()),
).Parser()

// Parse parses GitHub Flavored Markdown into a tree.
//
// Parse never fails: as in any Markdown parser, input that is not valid
// markup is kept as text.
func Parse(src string) *Root {
	source := []byte(src)
	doc := gfm.Parse(text.NewReader(source))
	c := converter{source: source}
	return &Root{Container{c.children(doc)}}
}

// converter turns goldmark's tree into ours.
type converter struct {
	source []byte
}

func (c *converter) children(n gast.Node) []Node {
	var out []Node
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		out = c.appendNode(out, child)
	}
	return out
}

// appendNode converts n and appends it to out, merging adjacent text so that
// "a\*b" is one Text node rather than three, as in mdast.
func (c *converter) appendNode(out []Node, n gast.Node) []Node {
	converted := c.convert(n)
	for _, node := range converted {
		if t, ok := node.(*Text); ok && len(out) > 0 {
			if prev, ok := out[len(out)-1].(*Text); ok {
				prev.Value += t.Value
				continue
			}
		}
		out = append(out, node)
	}
	return out
}

func (c *converter) convert(n gast.Node) []Node {
	switch n := n.(type) {
	case *gast.Paragraph, *gast.TextBlock:
		return []Node{&Paragraph{Container{c.children(n)}}}
	case *gast.Heading:
		return []Node{&Heading{Container: Container{c.children(n)}, Depth: n.Level}}
	case *gast.ThematicBreak:
		return []Node{&ThematicBreak{}}
	case *gast.Blockquote:
		return []Node{&Blockquote{Container{c.children(n)}}}
	case *gast.List:
		return []Node{c.list(n)}
	case *gast.ListItem:
		return []Node{c.listItem(n, false)}
	case *gast.FencedCodeBlock:
		lang, meta := "", ""
		if info := n.Info; info != nil {
			lang, meta, _ = strings.Cut(string(info.Segment.Value(c.source)), " ")
			meta = strings.TrimSpace(meta)
		}
		return []Node{&Code{Value: c.lines(n), Lang: unescape(lang), Meta: meta}}
	case *gast.CodeBlock:
		return []Node{&Code{Value: strings.TrimRight(c.lines(n), "\n")}}
	case *gast.HTMLBlock:
		v := c.lines(n)
		if n.HasClosure() {
			v += string(n.ClosureLine.Value(c.source))
		}
		return []Node{&HTML{Value: strings.TrimRight(v, "\n")}}
	case *gast.Text:
		v := string(n.Segment.Value(c.source))
		if !n.IsRaw() {
			v = unescape(v)
		}
		out := []Node{&Text{Value: v}}
		switch {
		case n.HardLineBreak():
			out = append(out, &Break{})
		case n.SoftLineBreak():
			out = append(out, &Text{Value: "\n"})
		}
		return out
	case *gast.String:
		return []Node{&Text{Value: string(n.Value)}}
	case *gast.Emphasis:
		if n.Level >= 2 {
			return []Node{&Strong{Container{c.children(n)}}}
		}
		return []Node{&Emphasis{Container{c.children(n)}}}
	case *east.Strikethrough:
		return []Node{&Delete{Container{c.children(n)}}}
	case *gast.CodeSpan:
		return []Node{&InlineCode{Value: c.codeSpan(n)}}
	case *gast.Link:
		return []Node{&Link{Container: Container{c.children(n)}, URL: unescape(string(n.Destination)), Title: unescape(string(n.Title))}}
	case *gast.AutoLink:
		url := string(n.URL(c.source))
		label := string(n.Label(c.source))
		if n.AutoLinkType == gast.AutoLinkEmail && !strings.HasPrefix(url, "mailto:") {
			url = "mailto:" + url
		}
		return []Node{&Link{Container: Container{[]Node{&Text{Value: label}}}, URL: url}}
	case *gast.Image:
		return []Node{&Image{URL: unescape(string(n.Destination)), Title: unescape(string(n.Title)), Alt: plainText(c.children(n))}}
	case *gast.RawHTML:
		var b strings.Builder
		for i := range n.Segments.Len() {
			seg := n.Segments.At(i)
			b.Write(seg.Value(c.source))
		}
		return []Node{&HTML{Value: b.String()}}
	case *east.Table:
		return []Node{c.table(n)}
	case *east.TaskCheckBox:
		// Handled by listItem.
		return nil
	default:
		// Unknown extension nodes keep their content.
		return c.children(n)
	}
}

func (c *converter) list(n *gast.List) *List {
	l := &List{Ordered: n.IsOrdered(), Spread: !n.IsTight}
	if l.Ordered {
		l.Start = n.Start
	}
	for item := n.FirstChild(); item != nil; item = item.NextSibling() {
		if li, ok := item.(*gast.ListItem); ok {
			l.Children = append(l.Children, c.listItem(li, l.Spread))
		}
	}
	return l
}

func (c *converter) listItem(n *gast.ListItem, spread bool) *ListItem {
	item := &ListItem{Container: Container{c.children(n)}, Spread: spread}
	// A task list item's checkbox is the first inline of its first block.
	if first := n.FirstChild(); first != nil {
		if box, ok := first.FirstChild().(*east.TaskCheckBox); ok {
			checked := box.IsChecked
			item.Checked = &checked
			if len(item.Children) > 0 {
				if p, ok := item.Children[0].(Parent); ok {
					trimLeadingSpace(p)
				}
			}
		}
	}
	return item
}

func (c *converter) table(n *east.Table) *Table {
	t := &Table{}
	for _, a := range n.Alignments {
		switch a {
		case east.AlignLeft:
			t.Align = append(t.Align, AlignLeft)
		case east.AlignRight:
			t.Align = append(t.Align, AlignRight)
		case east.AlignCenter:
			t.Align = append(t.Align, AlignCenter)
		default:
			t.Align = append(t.Align, AlignNone)
		}
	}
	for row := n.FirstChild(); row != nil; row = row.NextSibling() {
		r := &TableRow{}
		for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
			r.Children = append(r.Children, &TableCell{Container{c.children(cell)}})
		}
		t.Children = append(t.Children, r)
	}
	return t
}

func (c *converter) lines(n gast.Node) string {
	var b bytes.Buffer
	lines := n.Lines()
	for i := range lines.Len() {
		seg := lines.At(i)
		b.Write(seg.Value(c.source))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// codeSpan joins a code span's segments, stripping one space from each end
// when both are present, as CommonMark specifies.
func (c *converter) codeSpan(n *gast.CodeSpan) string {
	var b strings.Builder
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		switch t := child.(type) {
		case *gast.Text:
			b.Write(t.Segment.Value(c.source))
		case *gast.String:
			b.Write(t.Value)
		}
	}
	return strings.ReplaceAll(b.String(), "\n", " ")
}

func trimLeadingSpace(p Parent) {
	children := p.Nodes()
	if len(children) == 0 {
		return
	}
	if t, ok := children[0].(*Text); ok {
		t.Value = strings.TrimLeft(t.Value, " ")
		if t.Value == "" {
			p.SetNodes(children[1:])
		}
	}
}

// unescape resolves backslash escapes and character references in one
// pass, so that "\\&copy;" stays "&copy;" rather than becoming "©".
func unescape(s string) string {
	if !strings.ContainsAny(s, `\&`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s) && util.IsPunct(s[i+1]):
			b.WriteByte(s[i+1])
			i++
		case c == '&':
			end := strings.IndexByte(s[i:min(len(s), i+40)], ';')
			if end > 1 && isEntityName(s[i+1:i+end]) {
				ref := []byte(s[i : i+end+1])
				resolved := util.ResolveEntityNames(util.ResolveNumericReferences(ref))
				if string(resolved) != string(ref) {
					b.Write(resolved)
					i += end
					continue
				}
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// isEntityName reports whether name could sit between "&" and ";" in a
// character reference, such as "amp" or "#169".
func isEntityName(name string) bool {
	for i, r := range name {
		if !(r == '#' && i == 0) && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}
