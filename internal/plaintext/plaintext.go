// Package plaintext reads and writes the plain text of platforms with no
// markup, such as X and Twitch: incoming text becomes paragraphs with its
// URLs as links, and a Markdown tree is flattened with its links written
// out, or written as Markdown that reads well as it is.
package plaintext

import (
	"maps"
	"regexp"
	"strings"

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
	return shown(root, map[string]func(*markdown.Writer, markdown.Node) string{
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

// ReplaceInTables returns root with f applied to the text of its tables'
// cells, which lose their formatting. A table drawn in monospace is laid out
// around its text, so emoji placeholders in it are resolved before that. The
// tree passed in is not changed.
func ReplaceInTables(root *markdown.Root, f func(string) string) *markdown.Root {
	return &markdown.Root{Container: replaceInTables(root.Container, f)}
}

// Renderer flattens a Markdown tree to plain text: formatting is dropped,
// lists get "•" and numbers, block quotes become their paragraphs, and links
// are written as "label (url)". Blocks that render to nothing are left out.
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
func (r *Renderer) Render(root *markdown.Root) string { return r.blocks(root.Children) }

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

// replaceInTables does the work of ReplaceInTables for the blocks in c.
func replaceInTables(c markdown.Container, f func(string) string) markdown.Container {
	out := make([]markdown.Node, len(c.Children))
	for i, n := range c.Children {
		switch b := n.(type) {
		case *markdown.Blockquote:
			n = &markdown.Blockquote{Container: replaceInTables(b.Container, f)}
		case *markdown.List:
			list := *b
			list.Container = replaceInTables(b.Container, f)
			n = &list
		case *markdown.ListItem:
			item := *b
			item.Container = replaceInTables(b.Container, f)
			n = &item
		case *markdown.Table:
			table := *b
			table.Container = replaceInTables(b.Container, f)
			n = &table
		case *markdown.TableRow:
			n = &markdown.TableRow{Container: replaceInTables(b.Container, f)}
		case *markdown.TableCell:
			n = &markdown.TableCell{Container: markdown.Container{Children: []markdown.Node{markdown.T(f(markdown.PlainText(b)))}}}
		}
		out[i] = n
	}
	return markdown.Container{Children: out}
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
