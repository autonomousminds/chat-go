package teams

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/internal/codefence"
	"github.com/autonomousminds/chat-go/markdown"
)

// MessageToMarkdown converts the text of an incoming Teams message, which
// is a small subset of HTML, to Markdown: <at> mentions become @name, bold,
// italic, strikethrough, links and code become their Markdown forms, line
// breaks and the ends of blocks become newlines, other tags are dropped and
// entities are decoded. What Markdown would take for a rule, a heading, a
// backslash escape or an entity stays text.
func MessageToMarkdown(html string) string {
	return codefence.EscapeRules(htmlToMarkdown(strings.ReplaceAll(html, "\r\n", "\n")))
}

// ParseMessage parses the text of an incoming Teams message as Markdown.
// Text longer than maxParseLength is not parsed: it becomes one paragraph
// of plain text, as MessageToPlainText gives it.
func ParseMessage(html string) *markdown.Root {
	if len(html) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(MessageToPlainText(html))))
	}
	return markdown.Parse(MessageToMarkdown(html))
}

// MessageToPlainText converts the text of an incoming Teams message to
// plain text without reading it as Markdown: mentions become @name, line
// breaks and the ends of blocks become newlines, other tags are dropped and
// entities are decoded.
func MessageToPlainText(html string) string {
	html = cellBoundary.ReplaceAllString(mentionTag.ReplaceAllString(html, "@$1"), "$1 $2")
	var b strings.Builder
	done, last := 0, byte('\n') // last is the last byte written
	write := func(s string) {
		if s != "" {
			b.WriteString(s)
			last = s[len(s)-1]
		}
	}
	for _, loc := range anyTag.FindAllStringIndex(html, -1) {
		write(html[done:loc[0]])
		done = loc[1]
		tag := html[loc[0]:loc[1]]
		if blockEndTag.MatchString(tag) || blockStartTag.MatchString(tag) && last != '\n' {
			write("\n")
		}
	}
	write(html[done:])
	s := extraNewlines.ReplaceAllString(decodeEntities(b.String(), true), "\n\n")
	return strings.Trim(s, "\n")
}

// renderMarkdown renders a Markdown tree as the Markdown Teams shows:
// standard Markdown, with list continuation lines indented, since Teams ends
// a list item at an unindented line.
func renderMarkdown(root *markdown.Root) string {
	return markdown.RenderBlocks(root, nodeToTeams)
}

func nodeToTeams(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Text:
		return literalText(n.Value, false)
	case *markdown.Paragraph:
		return inlineToTeams(n.Children, true)
	case *markdown.Strong:
		return "**" + inlineToTeams(n.Children, false) + "**"
	case *markdown.Emphasis:
		return "_" + inlineToTeams(n.Children, false) + "_"
	case *markdown.Delete:
		return "~~" + inlineToTeams(n.Children, false) + "~~"
	case *markdown.Heading:
		return inlineToTeams(n.Children, false)
	case *markdown.InlineCode, *markdown.Code, *markdown.Image:
		// Written so that a backtick or a bracket inside can't end it early.
		return strings.TrimSuffix(markdown.String(n), "\n")
	case *markdown.Link:
		return "[" + linkLabel(n) + "](" + linkURL.Replace(n.URL) + ")"
	case *markdown.Blockquote:
		return markdown.RenderBlockquote(n, nodeToTeams, ">")
	case *markdown.List:
		return markdown.RenderList(n, nodeToTeams, markdown.ListStyle{Bullet: "-", IndentContinuation: true})
	case *markdown.Break:
		return "  \n" // a line break alone is a space in Markdown
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return tableToGFM(n)
	}
	return markdown.RenderChildren(n, nodeToTeams)
}

// inlineToTeams renders the inline nodes of a block or of formatted text.
// blockStart is whether they start a block.
func inlineToTeams(nodes []markdown.Node, blockStart bool) string {
	var b strings.Builder
	for i, child := range nodes {
		switch c := child.(type) {
		case *markdown.Text:
			s := literalText(c.Value, blockStart && i == 0)
			if i+1 < len(nodes) && strings.HasSuffix(s, "!") && !strings.HasSuffix(s, `\!`) {
				if _, ok := nodes[i+1].(*markdown.Link); ok {
					s = s[:len(s)-1] + `\!` // or the link would be an image
				}
			}
			b.WriteString(s)
		case *markdown.Emphasis:
			s := nodeToTeams(c)
			if insideWord(nodes, i) {
				s = "*" + s[1:len(s)-1] + "*" // "_" does nothing inside a word
			}
			b.WriteString(s)
		default:
			b.WriteString(nodeToTeams(c))
		}
	}
	return b.String()
}

// literalText returns text as Markdown that shows it as it is. It adds
// backslashes only where Markdown would read markup in it, as in __init__.
// lineStart is whether the text starts a block.
func literalText(text string, lineStart bool) string {
	core := strings.TrimSpace(text)
	if !strings.ContainsAny(core, "*_`~[]<>&\\#+-.)=|") {
		return text
	}
	const word = "x " // keeps the start of the text from starting a block
	prefix := word
	if lineStart {
		prefix = ""
	}
	if showsAs(markdown.Parse(prefix+core), prefix+core) {
		return text
	}
	at := strings.Index(text, core)
	escaped := strings.TrimSuffix(markdown.String(markdown.P(markdown.T(prefix+core))), "\n")
	return text[:at] + strings.TrimPrefix(escaped, prefix) + text[at+len(core):]
}

// insideWord reports whether nodes[i] touches a letter or digit of the text
// before or after it.
func insideWord(nodes []markdown.Node, i int) bool {
	if i > 0 {
		if t, ok := nodes[i-1].(*markdown.Text); ok {
			if r, _ := utf8.DecodeLastRuneInString(t.Value); t.Value != "" && isWord(r) {
				return true
			}
		}
	}
	if i+1 < len(nodes) {
		if t, ok := nodes[i+1].(*markdown.Text); ok {
			r, _ := utf8.DecodeRuneInString(t.Value)
			return t.Value != "" && isWord(r)
		}
	}
	return false
}

// showsAs reports whether root is one paragraph that shows text and nothing
// else, apart from links Markdown makes of bare URLs.
func showsAs(root *markdown.Root, text string) bool {
	if len(root.Children) != 1 {
		return false
	}
	p, ok := root.Children[0].(*markdown.Paragraph)
	if !ok {
		return false
	}
	for _, n := range p.Children {
		switch n.(type) {
		case *markdown.Text, *markdown.Link:
		default:
			return false
		}
	}
	return markdown.PlainText(p) == text
}

// linkLabel renders a link's label. A bracket without its other half would
// end the label early, or keep it from ending.
func linkLabel(n *markdown.Link) string {
	return markdown.RenderChildren(n, func(child markdown.Node) string {
		t, ok := child.(*markdown.Text)
		if !ok {
			return nodeToTeams(child)
		}
		s := literalText(t.Value, false)
		if s == t.Value && !balanced(s) {
			s = brackets.Replace(s)
		}
		return s
	})
}

// balanced reports whether every bracket in s has its other half.
func balanced(s string) bool {
	depth := 0
	for _, r := range s {
		switch r {
		case '[':
			depth++
		case ']':
			depth--
		}
		if depth < 0 {
			return false
		}
	}
	return depth == 0
}

// tableToGFM renders a table as a GFM table, which Teams draws natively.
func tableToGFM(t *markdown.Table) string {
	var lines []string
	for i, row := range t.Children {
		var cells []string
		for _, cell := range markdown.Children(row) {
			cells = append(cells, escapeTableCell(inlineToTeams(markdown.Children(cell), false)))
		}
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
		if i == 0 {
			lines = append(lines, "|"+strings.Repeat(" --- |", len(cells)))
		}
	}
	return strings.Join(lines, "\n")
}

// linkURL percent-encodes the characters that would end a link's URL.
var linkURL = strings.NewReplacer("(", "%28", ")", "%29", " ", "%20", "<", "%3C", ">", "%3E")

func escapeTableCell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return lineBreak.ReplaceAllString(s, " ")
}

// decodeEntities decodes the entities Teams sends, in one pass so that
// "&amp;lt;" becomes "&lt;". nbsp is decoded only for plain text.
func decodeEntities(s string, nbsp bool) string {
	return entity.ReplaceAllStringFunc(s, func(e string) string {
		if e == "&nbsp;" && !nbsp {
			return e
		}
		return entities[e]
	})
}

// maxParseLength is the longest incoming text parsed as Markdown, in bytes.
const maxParseLength = 16 << 10

// Go's regular expressions run in linear time, so these are safe on any
// input.
var (
	mentionTag    = regexp.MustCompile(`(?i)<at(?:\s[^>]*)?>([^<]+)</at>`)
	anyTag        = regexp.MustCompile(`<(?:/?[A-Za-z]|!--)[^>]*>`)
	blockEndTag   = regexp.MustCompile(`(?i)^<(?:br\b|/(?:p|div|li|tr|h[1-6]|blockquote|pre|table|ul|ol)\b)`)
	blockStartTag = regexp.MustCompile(`(?i)^<(?:p|div|li|tr|h[1-6]|blockquote|pre|table|ul|ol)\b`)
	cellBoundary  = regexp.MustCompile(`(?i)(</t[dh]>)\s*(<t[dh]\b)`)
	entity        = regexp.MustCompile(`&(?:lt|gt|amp|quot|#39|nbsp);`)
	extraNewlines = regexp.MustCompile(`\n{3,}`)
	lineBreak     = regexp.MustCompile(`\r\n|[\r\n]`)
)

var entities = map[string]string{
	"&lt;":   "<",
	"&gt;":   ">",
	"&amp;":  "&",
	"&quot;": `"`,
	"&#39;":  "'",
	"&nbsp;": "\u00a0",
}
