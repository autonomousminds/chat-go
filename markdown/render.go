package markdown

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// The helpers in this file are for adapters that render a tree to a
// platform's own format, such as Slack mrkdwn or WhatsApp text. Each takes a
// convert function that renders one node, and calls it for the children.

// RenderBlocks renders each child of root with convert and separates them
// with a blank line.
func RenderBlocks(root *Root, convert func(Node) string) string {
	parts := make([]string, len(root.Children))
	for i, n := range root.Children {
		parts[i] = convert(n)
	}
	return strings.Join(parts, "\n\n")
}

// RenderChildren renders n's children with convert and joins them, or
// returns n's value when it has no children. It is the fallback for a node a
// renderer has no rule for.
func RenderChildren(n Node, convert func(Node) string) string {
	children := Children(n)
	if len(children) == 0 {
		return Value(n)
	}
	var b strings.Builder
	for _, c := range children {
		b.WriteString(convert(c))
	}
	return b.String()
}

// ListStyle configures RenderList.
type ListStyle struct {
	// Bullet marks unordered items. Empty means "-".
	Bullet string
	// IndentContinuation indents every line of a multi-line block in an
	// item, such as a code block, to the item's content column. Enable it
	// where an unindented line would leave the item. Nested lists are always
	// indented.
	IndentContinuation bool
}

// RenderList renders a list with one item per line, numbering ordered
// items from l.Start and indenting nested lists under their item.
func RenderList(l *List, convert func(Node) string, style ListStyle) string {
	if style.Bullet == "" {
		style.Bullet = "-"
	}
	return strings.Join(listLines(l, "", convert, style), "\n")
}

func listLines(l *List, indent string, convert func(Node) string, style ListStyle) []string {
	var lines []string
	for i, item := range l.Children {
		prefix := style.Bullet
		if l.Ordered {
			prefix = strconv.Itoa(l.Start+i) + "."
		}
		marker := indent + prefix + " "
		// Content after the marker starts at this column, so "1. " needs
		// three spaces for a nested list to stay inside the item.
		contentIndent := strings.Repeat(" ", utf8.RuneCountInString(marker))
		var previous Node
		for _, child := range Children(item) {
			if nested, ok := child.(*List); ok {
				nestedLines := listLines(nested, contentIndent, convert, style)
				if len(nestedLines) == 0 {
					continue
				}
				if previous != nil {
					// A nested list can follow its parent's text directly,
					// except after HTML or when it is ordered and does not
					// start at 1: then it cannot interrupt a paragraph.
					_, afterHTML := previous.(*HTML)
					if afterHTML || nested.Ordered && nested.Start != 1 {
						lines = append(lines, "")
					}
					lines = append(lines, nestedLines...)
				} else {
					lines = append(lines, marker+nestedLines[0][len(contentIndent):])
					lines = append(lines, nestedLines[1:]...)
				}
				previous = child
				continue
			}
			text := convert(child)
			if strings.TrimSpace(text) == "" {
				continue
			}
			first, rest, _ := strings.Cut(text, "\n")
			if previous != nil {
				// Two blocks need a blank line between them or they merge.
				if first != "" {
					first = contentIndent + first
				}
				lines = append(lines, "", first)
			} else {
				lines = append(lines, marker+first)
			}
			if rest != "" || strings.Contains(text, "\n") {
				for _, line := range strings.Split(rest, "\n") {
					if style.IndentContinuation && line != "" {
						line = contentIndent + line
					}
					lines = append(lines, line)
				}
			}
			previous = child
		}
	}
	return lines
}

// RenderBlockquote renders a block quote with "> " before every line and
// blankLine between blocks. blankLine is usually ">"; use "> " for platforms
// that quote a line only when a space follows the marker.
func RenderBlockquote(q *Blockquote, convert func(Node) string, blankLine string) string {
	var lines []string
	for _, child := range q.Children {
		text := convert(child)
		if strings.TrimSpace(text) == "" {
			continue
		}
		if len(lines) > 0 {
			lines = append(lines, blankLine)
		}
		for _, line := range strings.Split(text, "\n") {
			if line == "" {
				lines = append(lines, blankLine)
			} else {
				lines = append(lines, "> "+line)
			}
		}
	}
	return strings.Join(lines, "\n")
}
