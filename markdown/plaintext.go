package markdown

import (
	"strconv"
	"strings"
)

// PlainText returns the text of n with all formatting removed.
//
// Blocks are separated by blank lines, list items and table rows by newlines,
// and table cells by tabs. Images contribute their alt text.
func PlainText(n Node) string { return plain(n, false) }

// PlainTextWithLinks is [PlainText], but keeps where links and images go:
// each is written as "label (url)", or as the address alone when the label
// is empty or is the address itself. A destination that cannot be opened
// from a message, such as a relative path, a fragment or a data: URL, is
// left out. It is for platforms that show plain text only.
func PlainTextWithLinks(n Node) string { return plain(n, true) }

// LinkText writes a link as plain text the way [PlainTextWithLinks] does.
func LinkText(label, url string) string {
	label = strings.TrimSpace(label)
	switch {
	case !shareable(url):
		return label
	case label == "":
		return url
	case isAddressLabel(label, url):
		return label
	}
	return label + " (" + url + ")"
}

// FromMarkdownToPlainText parses src and returns its plain text.
func FromMarkdownToPlainText(src string) string { return PlainText(Parse(src)) }

func plain(n Node, links bool) string {
	switch n := n.(type) {
	case Literal:
		return n.Text()
	case *Image:
		if links {
			return LinkText(n.Alt, n.URL)
		}
		return n.Alt
	case *Link:
		if links {
			return LinkText(joinPlain(n.Children, "", false, false), n.URL)
		}
		return joinPlain(n.Children, "", false, false)
	case *Break:
		return "\n"
	case *ThematicBreak:
		return ""
	case *Root:
		return joinPlain(n.Children, "\n\n", false, links)
	case *List:
		if text := joinPlain(n.Children, "\n", false, links); text != "" || !n.Ordered {
			return text
		}
		// The markers are all there is of a text such as "2026.".
		markers := make([]string, len(n.Children))
		for i := range markers {
			markers[i] = strconv.Itoa(n.Start+i) + "."
		}
		return strings.Join(markers, "\n")
	case *ListItem:
		parts := make([]Node, len(n.Children))
		for i, child := range n.Children {
			if list, ok := child.(*List); ok {
				child = &ListItem{Container: list.Container} // without markers: it is a list
			}
			parts[i] = child
		}
		return joinPlain(parts, "\n", false, links)
	case *Blockquote:
		return joinPlain(n.Children, "\n", false, links)
	case *Table:
		rows := make([]string, 0, len(n.Children))
		for _, row := range n.Children {
			// Drop rows with no content, such as an empty header row.
			if r := plain(row, links); strings.TrimSpace(r) != "" {
				rows = append(rows, r)
			}
		}
		return strings.Join(rows, "\n")
	case *TableRow:
		// Keep empty cells so the columns stay aligned.
		return joinPlain(n.Children, "\t", true, links)
	default:
		return joinPlain(Children(n), "", false, links)
	}
}

func plainText(nodes []Node) string { return joinPlain(nodes, "", false, false) }

func joinPlain(nodes []Node, sep string, keepEmpty, links bool) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if t := plain(n, links); keepEmpty || t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, sep)
}

// shareable reports whether url is absolute (a scheme, or "//") and not a
// data: URL.
func shareable(url string) bool {
	if strings.HasPrefix(url, "//") {
		return true
	}
	scheme, _, ok := strings.Cut(url, ":")
	if !ok || scheme == "" || strings.EqualFold(scheme, "data") || !isASCIILetter(scheme[0]) {
		return false
	}
	for i := 1; i < len(scheme); i++ {
		if c := scheme[i]; !isASCIILetter(c) && !isASCIIDigit(c) && c != '+' && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

// isAddressLabel reports whether a link's text is its own address, as in a
// bare URL or an autolink. GFM adds http:// to a www. address and mailto: to
// an email address, so those forms count too.
func isAddressLabel(label, url string) bool {
	return label == url ||
		(len(label) >= 4 && strings.EqualFold(label[:4], "www.") && url == "http://"+label) ||
		(strings.Contains(label, "@") && url == "mailto:"+label)
}

func isASCIILetter(c byte) bool { return 'a' <= c|0x20 && c|0x20 <= 'z' }
func isASCIIDigit(c byte) bool  { return '0' <= c && c <= '9' }
