package markdown

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// gfm parses CommonMark with the GitHub extensions that chat platforms
// commonly speak: tables, strikethrough, task lists and bare-URL autolinks.
var gfm = goldmark.New(
	goldmark.WithParser(parser.NewParser(
		parser.WithBlockParsers(parser.DefaultBlockParsers()...),
		parser.WithInlineParsers(limitedInlineParsers()...),
		parser.WithParagraphTransformers(util.Prioritized(references{}, 100)),
	)),
	goldmark.WithExtensions(tables{}, taskItems{}, bareURLs{}),
).Parser()

// Parse parses GitHub Flavored Markdown into a tree.
//
// Parse never fails: as in any Markdown parser, input that is not valid
// markup is kept as text.
func Parse(src string) *Root {
	src = normalizer.Replace(src)
	if !strings.HasSuffix(src, "\n") {
		src += "\n" // goldmark drops the language of a fence that ends the text
	}
	source := []byte(src)
	doc := gfm.Parse(text.NewReader(source))
	c := converter{source: source}
	root := &Root{Container{c.children(doc)}}
	linkAddresses(root)
	return root
}

// normalizer turns every line ending into "\n", and replaces the NUL
// characters CommonMark forbids. goldmark does neither.
var normalizer = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\x00", "\uFFFD")

// converter turns goldmark's tree into ours.
type converter struct {
	source []byte
	depth  int // of the node being converted
}

// maxDepth is how deep a tree Parse builds. Containers nested deeper, which
// only a hostile message has, are left out and their content kept: the
// JSON decoders of Go and JavaScript fail on trees a few thousand deep.
const maxDepth = 128

func (c *converter) children(n gast.Node) []Node {
	var out []Node
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		if t, ok := child.(*gast.Text); ok {
			var nodes []Node
			nodes, child = c.text(t)
			out = append(out, nodes...)
			continue
		}
		out = append(out, c.convertNested(child)...)
	}
	return mergeText(out)
}

// text converts a run of text, and returns the last node of the run.
// goldmark splits text at characters that could have been markup, so a
// reference such as "&amp;" may be in pieces.
func (c *converter) text(first *gast.Text) ([]Node, gast.Node) {
	last := first
	for !last.SoftLineBreak() && !last.HardLineBreak() {
		next, ok := last.NextSibling().(*gast.Text)
		if !ok || next.Segment.Start != last.Segment.Stop {
			break
		}
		last = next
	}
	stop := last.Segment.Stop
	run := first.Segment.WithStop(stop)
	v := string(run.Value(c.source))
	hard := last.HardLineBreak()
	if last.SoftLineBreak() && c.source[stop] == '\n' && endsInEscape(v) {
		// goldmark misses the "\\" that breaks the line after an escaped one.
		v, hard = v[:len(v)-1], true
	} else if last.SoftLineBreak() || last.HardLineBreak() && c.source[stop] == ' ' {
		// White space before a line ending is not text; goldmark keeps some.
		v = strings.TrimRight(v, " \t")
	}
	out := []Node{T(unescape(v))}
	switch {
	case hard:
		out = append(out, &Break{})
	case last.SoftLineBreak():
		out = append(out, T("\n"))
	}
	return out, last
}

// endsInEscape reports whether s ends in a backslash that is not itself
// escaped.
func endsInEscape(s string) bool {
	return strings.HasSuffix(s, `\`) && !escapedAt(s, len(s)-1)
}

// convertNested is convert, one level further down the tree.
func (c *converter) convertNested(n gast.Node) []Node {
	if c.depth >= maxDepth && isContainer(n) {
		return c.children(n)
	}
	c.depth++
	defer func() { c.depth-- }()
	return c.convert(n)
}

// mergeText joins adjacent text into one Text node, as in mdast, and drops
// empty text. It reuses nodes.
func mergeText(nodes []Node) []Node {
	out := nodes[:0]
	for i := 0; i < len(nodes); {
		var run []string
		for ; i < len(nodes); i++ {
			t, ok := nodes[i].(*Text)
			if !ok {
				break
			}
			run = append(run, t.Value)
		}
		if value := strings.Join(run, ""); value != "" {
			out = append(out, T(value))
		}
		if i < len(nodes) {
			out = append(out, nodes[i])
			i++
		}
	}
	return out
}

// isContainer reports whether n can hold a node like itself.
func isContainer(n gast.Node) bool {
	switch n.(type) {
	case *gast.Blockquote, *gast.List, *gast.ListItem, *gast.Emphasis, *east.Strikethrough:
		return true
	}
	return false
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
		return []Node{c.listItem(n)}
	case *gast.FencedCodeBlock:
		lang, meta := "", ""
		if info := n.Info; info != nil {
			lang = string(info.Segment.Value(c.source))
			if i := strings.IndexAny(lang, " \t"); i >= 0 {
				lang, meta = lang[:i], unescape(strings.TrimSpace(lang[i:]))
			}
		}
		return []Node{&Code{Value: strings.TrimSuffix(c.lines(n), "\n"), Lang: unescape(lang), Meta: meta}}
	case *gast.CodeBlock:
		return []Node{&Code{Value: strings.TrimRight(c.lines(n), "\n")}}
	case *gast.HTMLBlock:
		v := c.lines(n)
		if n.HasClosure() {
			v += string(n.ClosureLine.Value(c.source))
		}
		return []Node{&HTML{Value: strings.TrimRight(v, "\n")}}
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
		if inCell(n) {
			// In a table, "|" is escaped everywhere.
			url, label = strings.ReplaceAll(url, `\|`, "|"), strings.ReplaceAll(label, `\|`, "|")
		}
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
	l := &List{Ordered: n.IsOrdered(), Spread: spread(n)}
	if l.Ordered {
		l.Start = n.Start
	}
	for item := n.FirstChild(); item != nil; item = item.NextSibling() {
		if li, ok := item.(*gast.ListItem); ok {
			l.Children = append(l.Children, c.listItem(li))
		}
	}
	return l
}

func (c *converter) listItem(n *gast.ListItem) *ListItem {
	item := &ListItem{Container: Container{c.children(n)}, Spread: spread(n)}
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

// spread reports whether a blank line separates two children of n.
func spread(n gast.Node) bool {
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		if child.PreviousSibling() != nil && child.HasBlankPreviousLines() {
			return true
		}
	}
	return false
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
	return b.String()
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
	code := strings.ReplaceAll(b.String(), "\n", " ")
	if inExcessCell(n) {
		// goldmark does this for the cells it made itself.
		code = strings.ReplaceAll(code, `\|`, "|")
	}
	return code
}

func trimLeadingSpace(p Parent) {
	children := p.Nodes()
	if len(children) == 0 {
		return
	}
	if t, ok := children[0].(*Text); ok {
		t.Value = strings.TrimLeft(t.Value, " \t")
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
		if s[i] == '\\' && i+1 < len(s) && util.IsPunct(s[i+1]) {
			i++
		} else if value, n := characterReference(s[i:]); n > 0 {
			b.WriteString(value)
			i += n - 1
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// characterReference resolves the reference that s starts with, such as
// "&amp;", "&#169;" or "&#xA9;", and returns its length, or 0 for none.
func characterReference(s string) (value string, n int) {
	if s[0] != '&' {
		return "", 0
	}
	name, _, ok := strings.Cut(s[1:min(len(s), maxReference)], ";")
	if !ok {
		return "", 0
	}
	n = len("&") + len(name) + len(";")
	if digits, ok := strings.CutPrefix(name, "#"); ok {
		base, longest := 10, 7
		if hex := strings.TrimLeft(digits, "xX"); len(hex) == len(digits)-1 {
			digits, base, longest = hex, 16, 6
		}
		code, err := strconv.ParseUint(digits, base, 32)
		if err != nil || len(digits) > longest {
			return "", 0
		}
		if code == 0 {
			code = utf8.RuneError
		}
		return string(rune(code)), n
	}
	if entity, ok := util.LookUpHTML5EntityByName(name); ok {
		return string(entity.Characters), n
	}
	return "", 0
}

// maxReference bounds the length of a character reference. The longest is
// "&CounterClockwiseContourIntegral;".
const maxReference = 40
