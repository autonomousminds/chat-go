package markdown

import "strings"

// PlainText returns the text of n with all formatting removed.
//
// Blocks are separated by blank lines, list items and table rows by newlines,
// and table cells by tabs. Images contribute their alt text.
func PlainText(n Node) string {
	switch n := n.(type) {
	case Literal:
		return n.Text()
	case *Image:
		return n.Alt
	case *Break:
		return "\n"
	case *ThematicBreak:
		return ""
	case *Root:
		return joinPlain(n.Children, "\n\n", false)
	case *List, *ListItem, *Blockquote:
		return joinPlain(Children(n), "\n", false)
	case *Table:
		rows := make([]string, 0, len(n.Children))
		for _, row := range n.Children {
			// Drop rows with no content, such as an empty header row.
			if r := PlainText(row); strings.TrimSpace(r) != "" {
				rows = append(rows, r)
			}
		}
		return strings.Join(rows, "\n")
	case *TableRow:
		// Keep empty cells so the columns stay aligned.
		return joinPlain(n.Children, "\t", true)
	default:
		return joinPlain(Children(n), "", false)
	}
}

// FromMarkdownToPlainText parses src and returns its plain text.
func FromMarkdownToPlainText(src string) string { return PlainText(Parse(src)) }

func plainText(nodes []Node) string { return joinPlain(nodes, "", false) }

func joinPlain(nodes []Node, sep string, keepEmpty bool) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if t := PlainText(n); keepEmpty || t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, sep)
}
