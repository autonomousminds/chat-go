// Package plaintext reads and writes the plain text of platforms with no
// markup, such as X and Twitch: incoming text becomes paragraphs with its
// URLs as links, and a Markdown tree or a card is flattened with its links
// written out, or written as Markdown that reads well as it is.
package plaintext

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/linktext"
	"github.com/autonomousminds/chat-go/markdown"
)

// Parse returns a tree with one paragraph per non-empty block, keeping the
// blocks' line breaks, with URLs made links. The text is never read as
// Markdown, where "#topic" would be a heading and "2 * 3 * 4" emphasis.
func Parse(blocks ...string) *markdown.Root {
	root := &markdown.Root{}
	for _, block := range blocks {
		if block != "" {
			root.Children = append(root.Children, &markdown.Paragraph{Container: markdown.Container{Children: linkify(block)}})
		}
	}
	return root
}

// ToMarkdown returns Markdown that shows blocks of plain text as they are,
// each as a paragraph.
func ToMarkdown(blocks ...string) string {
	return strings.TrimSpace(markdown.String(Parse(blocks...), markdown.StringifyOptions{}))
}

// Markdown writes a tree as Markdown for platforms that show it as it is,
// such as SMS and Messenger: without the backslashes and angle brackets that
// only a Markdown reader would hide, and with tables as monospace blocks.
func Markdown(root *markdown.Root) string {
	return shown(DrawTables(root, nil), map[string]func(*markdown.Writer, markdown.Node) string{
		"table": func(w *markdown.Writer, n markdown.Node) string {
			return w.Node(markdown.CodeBlock(markdown.TableASCII(n.(*markdown.Table)), ""))
		},
	})
}

// MarkdownWithTables is Markdown, but leaves tables in Markdown, whose cells
// keep the addresses of their links. It is for platforms with room for them,
// such as email.
func MarkdownWithTables(root *markdown.Root) string { return shown(root, nil) }

// shown writes root with the handlers in shownMarkdown and extra.
func shown(root *markdown.Root, extra map[string]func(*markdown.Writer, markdown.Node) string) string {
	handlers := maps.Clone(shownMarkdown)
	maps.Copy(handlers, extra)
	return strings.TrimSpace(markdown.String(root, markdown.StringifyOptions{Handlers: handlers}))
}

var shownMarkdown = map[string]func(*markdown.Writer, markdown.Node) string{
	"text":  func(_ *markdown.Writer, n markdown.Node) string { return n.(*markdown.Text).Value },
	"break": func(*markdown.Writer, markdown.Node) string { return "\n" },
	"link": func(w *markdown.Writer, n markdown.Node) string {
		link := n.(*markdown.Link)
		label := w.Inline(link.Children)
		if label == link.URL || "mailto:"+label == link.URL {
			return label
		}
		return "[" + label + "](" + linktext.Destination(link.URL) + ")"
	},
}

// CardText returns the text of a card as Markdown for platforms with no cards.
// Buttons that need the bot are left out, as nobody could press them, but link
// buttons and images are written as "label (url)", like links.
func CardText(c *card.Card) string {
	shown := *c
	shown.Children = writeLinks(append([]card.Child{card.Image{URL: c.ImageURL}}, c.Children...))
	return card.FallbackText(&shown)
}

// DrawTables returns root with its tables ready to be drawn in monospace,
// where nothing can be formatted or opened: cells have only text, and the
// addresses of their links and images are listed below the table, as in
//
//	Report    | Owner
//	----------|------
//	Sales [1] | Anna
//
//	[1] https://example.com/sales
//
// A table is laid out around its text, so replace, unless it is nil, is applied
// to each cell's text here, to resolve emoji placeholders. The tree passed in
// is not changed, and drawing the tables of the result again changes nothing.
func DrawTables(root *markdown.Root, replace func(string) string) *markdown.Root {
	return &markdown.Root{Container: tableDrawer{replace, true}.blocks(root.Container)}
}

// DrawTablesAlone is DrawTables without the addresses, for a message with no
// room for them.
func DrawTablesAlone(root *markdown.Root, replace func(string) string) *markdown.Root {
	return &markdown.Root{Container: tableDrawer{replace, false}.blocks(root.Container)}
}

// Renderer flattens a Markdown tree to plain text: formatting is dropped,
// lists get "•" and numbers, block quotes become their paragraphs, and links
// are written as "label (url)", or below the table that they are in when it is
// drawn in ASCII. Blocks that render to nothing are left out.
// Its fields change how some nodes are written.
type Renderer struct {
	// Code renders a code block; nil writes its text as it is.
	Code func(c *markdown.Code) string
	// Table renders a table; nil draws it in ASCII.
	Table func(t *markdown.Table) string
	// ThematicBreak is written for a horizontal rule.
	ThematicBreak string
}

// Render renders root.
func (r *Renderer) Render(root *markdown.Root) string {
	if r.Table == nil {
		root = DrawTables(root, nil)
	}
	return r.blocks(root.Children)
}

// Inline renders the children of n, such as a table cell, as one string.
func (r *Renderer) Inline(n markdown.Node) string {
	var b strings.Builder
	for _, c := range markdown.Children(n) {
		b.WriteString(r.node(c, false))
	}
	return b.String()
}

// blocks renders blocks separated by blank lines, leaving out those that
// render to nothing.
func (r *Renderer) blocks(nodes []markdown.Node) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if t := r.node(n, false); strings.TrimSpace(t) != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n\n")
}

// node renders one node. inLink is set inside a link's label, where an image
// contributes its alt text alone.
func (r *Renderer) node(n markdown.Node, inLink bool) string {
	switch n := n.(type) {
	case *markdown.Text:
		return n.Value
	case *markdown.InlineCode:
		return n.Value
	case *markdown.HTML:
		return n.Value
	case *markdown.Code:
		if r.Code != nil {
			return r.Code(n)
		}
		return n.Value
	case *markdown.Table:
		if r.Table != nil {
			return r.Table(n)
		}
		return markdown.TableASCII(n)
	case *markdown.ThematicBreak:
		return r.ThematicBreak
	case *markdown.Break:
		return "\n"
	case *markdown.Link:
		var label strings.Builder
		for _, c := range n.Children {
			label.WriteString(r.node(c, true))
		}
		return markdown.LinkText(label.String(), n.URL)
	case *markdown.Image:
		if inLink {
			return n.Alt
		}
		return markdown.LinkText(n.Alt, n.URL)
	case *markdown.List:
		return markdown.RenderList(n, func(c markdown.Node) string { return r.node(c, false) },
			markdown.ListStyle{Bullet: "•", IndentContinuation: true})
	case *markdown.Blockquote:
		return r.blocks(n.Children)
	}
	var b strings.Builder
	for _, c := range markdown.Children(n) {
		b.WriteString(r.node(c, inLink))
	}
	return b.String()
}

// writeLinks returns children with their link buttons and images as text.
func writeLinks(children []card.Child) []card.Child {
	out := make([]card.Child, len(children))
	for i, child := range children {
		switch c := child.(type) {
		case card.Image:
			child = card.Text{Content: markdown.LinkText(c.Alt, c.URL)}
		case card.Actions:
			var lines []string
			for _, action := range c {
				if l, ok := action.(card.LinkButton); ok {
					lines = append(lines, markdown.LinkText(l.Label, l.URL))
				}
			}
			child = card.Text{Content: strings.Join(lines, "\n")}
		case card.Section:
			child = card.Section(writeLinks(c))
		}
		out[i] = child
	}
	return out
}

// tableDrawer does the work of DrawTables.
type tableDrawer struct {
	replace       func(string) string // of a cell's text, or nil
	withAddresses bool
}

// blocks draws the tables in c.
func (d tableDrawer) blocks(c markdown.Container) markdown.Container {
	out := make([]markdown.Node, 0, len(c.Children))
	for _, n := range c.Children {
		switch b := n.(type) {
		case *markdown.Blockquote:
			n = &markdown.Blockquote{Container: d.blocks(b.Container)}
		case *markdown.List:
			list := *b
			list.Container = d.blocks(b.Container)
			n = &list
		case *markdown.ListItem:
			item := *b
			item.Container = d.blocks(b.Container)
			n = &item
		case *markdown.Table:
			table, addresses := d.table(b)
			out = append(out, table)
			if len(addresses.Children) > 0 {
				out = append(out, addresses)
			}
			continue
		}
		out = append(out, n)
	}
	return markdown.Container{Children: out}
}

// table returns t with only text in its cells, and a paragraph with the
// addresses that the text refers to by number.
func (d tableDrawer) table(t *markdown.Table) (*markdown.Table, *markdown.Paragraph) {
	var addresses tableAddresses
	table := *t
	table.Children = make([]markdown.Node, len(t.Children))
	for i, row := range t.Children {
		cells := make([]markdown.Node, 0, len(markdown.Children(row)))
		for _, cell := range markdown.Children(row) {
			text := markdown.PlainText(cell)
			if d.withAddresses {
				text = addresses.text(cell)
			}
			if d.replace != nil {
				text = d.replace(text)
			}
			cells = append(cells, &markdown.TableCell{Container: markdown.Container{Children: []markdown.Node{markdown.T(text)}}})
		}
		table.Children[i] = &markdown.TableRow{Container: markdown.Container{Children: cells}}
	}
	p := markdown.P()
	for i, url := range addresses {
		if i > 0 {
			p.Children = append(p.Children, &markdown.Break{})
		}
		url = linktext.Destination(url) // written bare, it would end at a space
		label := strings.TrimPrefix(strings.TrimPrefix(url, "mailto:"), "tel:")
		p.Children = append(p.Children, markdown.T(fmt.Sprintf("[%d] ", i+1)), markdown.A(url, markdown.T(label)))
	}
	return &table, p
}

// tableAddresses are the addresses that the text of a table's cells leaves out,
// each once.
type tableAddresses []string

// text returns the text of n, with the number of its address after each link
// and image whose text does not give it.
func (a *tableAddresses) text(n markdown.Node) string {
	label := markdown.PlainText(n)
	var url string
	switch n := n.(type) {
	case *markdown.Link:
		url = n.URL
	case *markdown.Image:
		url = n.URL
	default:
		if len(markdown.Children(n)) == 0 {
			return label
		}
		var b strings.Builder
		for _, c := range markdown.Children(n) {
			b.WriteString(a.text(c))
		}
		return b.String()
	}
	if markdown.LinkText(label, url) == strings.TrimSpace(label) {
		return label // its own address, or one that can't be opened
	}
	i := slices.Index(*a, url)
	if i < 0 {
		i = len(*a)
		*a = append(*a, url)
	}
	return strings.TrimSpace(fmt.Sprintf("%s [%d]", label, i+1))
}

var urlPattern = regexp.MustCompile(`https?://[^\s<>"'\]]+`)

// linkify turns the URLs in text into link nodes.
func linkify(text string) []markdown.Node {
	var nodes []markdown.Node
	last := 0
	for {
		m := urlPattern.FindStringIndex(text[last:])
		if m == nil {
			break
		}
		start := last + m[0]
		if start > last {
			nodes = append(nodes, &markdown.Text{Value: text[last:start]})
		}
		url := trimURL(text[start : last+m[1]])
		nodes = append(nodes, &markdown.Link{URL: url, Container: markdown.Container{Children: []markdown.Node{&markdown.Text{Value: url}}}})
		last = start + len(url) // what was trimmed may hold another URL
	}
	if last < len(text) {
		nodes = append(nodes, &markdown.Text{Value: text[last:]})
	}
	return nodes
}

// trimURL cuts a URL found in text before a ")" that closes a parenthesis
// opened outside it, and drops the punctuation of the sentence it ends.
func trimURL(url string) string {
	depth := 0
	for i, r := range url {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth < 0 {
			url = url[:i]
			break
		}
	}
	return strings.TrimRight(url, ".,;:!?")
}
