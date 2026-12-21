package x

import (
	"regexp"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// ParseText reads the text of a post or DM as a Markdown tree. X text is
// plain, so it is not parsed as Markdown, where "#topic" would become a
// heading and "2 * 3 * 4" emphasis: each block between blank lines becomes
// a paragraph, keeping its line breaks, and URLs become links.
func ParseText(text string) *markdown.Root {
	root := &markdown.Root{}
	for _, block := range blockSeparator.Split(text, -1) {
		if block != "" {
			root.Children = append(root.Children, &markdown.Paragraph{Container: markdown.Container{Children: splitLinks(block)}})
		}
	}
	return root
}

// RenderMarkdown renders a Markdown tree as plain text for X: formatting is
// dropped, lists get "•" and numbers, block quotes become their paragraphs,
// tables are drawn in ASCII, code blocks lose their fences and links are
// written as "label (url)". Blocks that render to nothing are left out.
func RenderMarkdown(root *markdown.Root) string {
	return joinBlocks(root.Children)
}

// CardText renders a card as plain text. X has no interactive cards, and a
// button press could not reach the bot, so buttons are left out; link
// buttons and links are written as "label: url".
func CardText(c *card.Card) string {
	var parts []string
	if c.Title != "" {
		parts = append(parts, c.Title)
	}
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if t := cardChildText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

var (
	blockSeparator = regexp.MustCompile(`\n{2,}`)
	urlPattern     = regexp.MustCompile(`https?://[^\s<>"')\]]+`)
)

// splitLinks turns the URLs in text into link nodes.
func splitLinks(text string) []markdown.Node {
	var nodes []markdown.Node
	last := 0
	for _, m := range urlPattern.FindAllStringIndex(text, -1) {
		if m[0] > last {
			nodes = append(nodes, &markdown.Text{Value: text[last:m[0]]})
		}
		url := text[m[0]:m[1]]
		nodes = append(nodes, &markdown.Link{URL: url, Container: markdown.Container{Children: []markdown.Node{&markdown.Text{Value: url}}}})
		last = m[1]
	}
	if last < len(text) {
		nodes = append(nodes, &markdown.Text{Value: text[last:]})
	}
	return nodes
}

// joinBlocks renders blocks separated by blank lines, leaving out those
// that render to nothing.
func joinBlocks(nodes []markdown.Node) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if t := nodeText(n, false); strings.TrimSpace(t) != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n\n")
}

// nodeText renders one node. inLink is set inside a link's label, where an
// image contributes its alt text alone.
func nodeText(n markdown.Node, inLink bool) string {
	switch n := n.(type) {
	case *markdown.Text:
		return n.Value
	case *markdown.InlineCode:
		return n.Value
	case *markdown.HTML:
		return n.Value
	case *markdown.Code:
		return trimBlankLines(n.Value)
	case *markdown.Table:
		return markdown.TableASCII(n)
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Break:
		return "\n"
	case *markdown.Link:
		var label strings.Builder
		for _, c := range n.Children {
			label.WriteString(nodeText(c, true))
		}
		return markdown.LinkText(label.String(), n.URL)
	case *markdown.Image:
		if inLink {
			return n.Alt
		}
		return markdown.LinkText(n.Alt, n.URL)
	case *markdown.List:
		return markdown.RenderList(n, func(c markdown.Node) string { return nodeText(c, false) },
			markdown.ListStyle{Bullet: "•", IndentContinuation: true})
	case *markdown.Blockquote:
		return joinBlocks(n.Children)
	}
	var b strings.Builder
	for _, c := range markdown.Children(n) {
		b.WriteString(nodeText(c, inLink))
	}
	return b.String()
}

// trimBlankLines drops blank lines from the start and end of a code block.
func trimBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	start, end := 0, len(lines)
	for start < end && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[start:end], "\n")
}

func cardChildText(child card.Child) string {
	switch c := child.(type) {
	case card.Text:
		return c.Content
	case card.Image:
		return c.URL
	case card.Divider:
		return "---"
	case card.Link:
		return labelled(c.Label, c.URL)
	case card.Actions:
		var lines []string
		for _, action := range c {
			if l, ok := action.(card.LinkButton); ok {
				lines = append(lines, labelled(l.Label, l.URL))
			}
		}
		return strings.Join(lines, "\n")
	case card.Section:
		var lines []string
		for _, sc := range c {
			if t := cardChildText(sc); t != "" {
				lines = append(lines, t)
			}
		}
		return strings.Join(lines, "\n")
	}
	return card.ChildFallbackText(child)
}

func labelled(label, url string) string {
	if label == "" || label == url {
		return url
	}
	return label + ": " + url
}
