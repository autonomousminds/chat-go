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
	r := listRenderer{convert, style}
	return strings.Join(r.list(l, ""), "\n")
}

// listRenderer renders a list and those nested in it to lines.
type listRenderer struct {
	convert func(Node) string
	style   ListStyle
}

func (r listRenderer) list(l *List, indent string) []string {
	var lines []string
	for i, item := range l.Children {
		prefix := r.style.Bullet
		if l.Ordered {
			prefix = strconv.Itoa(l.Start+i) + "."
		}
		lines = append(lines, r.item(item, indent+prefix+" ", taskBox(item))...)
	}
	return lines
}

// taskBox returns the box of a task list item, or "" for any other item.
func taskBox(item Node) string {
	li, ok := item.(*ListItem)
	switch {
	case !ok || li.Checked == nil:
		return ""
	case *li.Checked:
		return "[x] "
	}
	return "[ ] "
}

// item renders the blocks of a list item, the first of them after marker and,
// when it is a paragraph, box. An item without content is its marker: "2026."
// on a line of its own is a list to Markdown.
func (r listRenderer) item(item Node, marker, box string) []string {
	// Content after the marker starts at this column, so "1. " needs
	// three spaces for a nested list to stay inside the item.
	indent := strings.Repeat(" ", utf8.RuneCountInString(marker))
	var lines []string
	var previous Node
	for _, child := range Children(item) {
		nested, isList := child.(*List)
		var block []string // each line with its indent
		if isList {
			block = r.list(nested, indent)
		} else {
			block = r.block(child, indent)
		}
		if len(block) == 0 {
			continue
		}
		switch {
		case previous == nil:
			if _, ok := child.(*Paragraph); !ok && box != "" {
				// A code block or list needs a line of its own.
				lines = append(lines, marker+strings.TrimRight(box, " "))
				if !isList {
					lines = append(lines, "")
				}
				break
			}
			block[0] = marker + box + strings.TrimPrefix(block[0], indent)
		case !isList || !followsDirectly(nested, previous):
			lines = append(lines, "")
		}
		lines = append(lines, block...)
		previous = child
	}
	if len(lines) == 0 {
		lines = append(lines, strings.TrimRight(marker+box, " "))
	}
	return lines
}

// block renders a block other than a list, or returns nil if it is blank.
func (r listRenderer) block(n Node, indent string) []string {
	text := r.convert(n)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if line != "" && (i == 0 || r.style.IndentContinuation) {
			lines[i] = indent + line
		}
	}
	return lines
}

// followsDirectly reports whether a nested list can start on the line after
// previous. It cannot after HTML, nor after a paragraph when it is ordered
// and does not start at 1. Any other two blocks need a blank line between
// them or they merge.
func followsDirectly(nested *List, previous Node) bool {
	_, afterHTML := previous.(*HTML)
	return !afterHTML && (!nested.Ordered || nested.Start == 1)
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
