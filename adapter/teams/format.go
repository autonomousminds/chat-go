package teams

import (
	"regexp"
	"strings"

	"github.com/autonomousminds/chat-go/markdown"
)

// MessageToMarkdown converts the text of an incoming Teams message, which
// is a small subset of HTML, to Markdown: <at> mentions become @name, bold,
// italic, strikethrough, links and code become their Markdown forms, line
// breaks and the ends of blocks become newlines, other tags are dropped and
// entities are decoded.
func MessageToMarkdown(html string) string {
	s := mentionTag.ReplaceAllString(html, "@$1")
	s = boldTag.ReplaceAllString(s, "**$2**")
	s = italicTag.ReplaceAllString(s, "_${2}_")
	s = strikeTag.ReplaceAllString(s, "~~$2~~")
	s = linkTag.ReplaceAllString(s, "[$2]($1)")
	s = codeTag.ReplaceAllString(s, "`$1`")
	s = preTag.ReplaceAllString(s, "```\n$1\n```")
	s = ruleLine.ReplaceAllString(s, `$1\$2$3`)
	s = paragraphBreak.ReplaceAllString(s, "\n\n")
	s = blockEnd.ReplaceAllString(s, "\n")
	s = anyTag.ReplaceAllString(s, "")
	return strings.Trim(decodeEntities(s, false), "\n")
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
	s := mentionTag.ReplaceAllString(html, "@$1")
	s = anyTag.ReplaceAllStringFunc(s, func(tag string) string {
		if blockEndTag.MatchString(tag) {
			return "\n"
		}
		return ""
	})
	s = decodeEntities(s, true)
	s = extraNewlines.ReplaceAllString(s, "\n\n")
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
	case *markdown.Strong:
		return "**" + markdown.RenderChildren(n, nodeToTeams) + "**"
	case *markdown.Emphasis:
		return "_" + markdown.RenderChildren(n, nodeToTeams) + "_"
	case *markdown.Delete:
		return "~~" + markdown.RenderChildren(n, nodeToTeams) + "~~"
	case *markdown.InlineCode, *markdown.Code, *markdown.Image:
		// Written so that a backtick or a bracket inside can't end it early.
		return strings.TrimSuffix(markdown.String(n), "\n")
	case *markdown.Link:
		return "[" + markdown.RenderChildren(n, nodeToTeams) + "](" + linkURL.Replace(n.URL) + ")"
	case *markdown.Blockquote:
		return markdown.RenderBlockquote(n, nodeToTeams, ">")
	case *markdown.List:
		return markdown.RenderList(n, nodeToTeams, markdown.ListStyle{Bullet: "-", IndentContinuation: true})
	case *markdown.Break:
		return "\n"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return tableToGFM(n)
	}
	return markdown.RenderChildren(n, nodeToTeams)
}

// tableToGFM renders a table as a GFM table, which Teams draws natively.
func tableToGFM(t *markdown.Table) string {
	var lines []string
	for i, row := range t.Children {
		var cells []string
		for _, cell := range markdown.Children(row) {
			cells = append(cells, escapeTableCell(markdown.RenderChildren(cell, nodeToTeams)))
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
	s = strings.ReplaceAll(s, `\`, `\\`)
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
	mentionTag = regexp.MustCompile(`(?i)<at(?:\s[^>]*)?>([^<]+)</at>`)
	boldTag    = regexp.MustCompile(`(?i)<(b|strong)>([^<]+)</(?:b|strong)>`)
	italicTag  = regexp.MustCompile(`(?i)<(i|em)>([^<]+)</(?:i|em)>`)
	strikeTag  = regexp.MustCompile(`(?i)<(s|strike)>([^<]+)</(?:s|strike)>`)
	linkTag    = regexp.MustCompile(`(?i)<a\s[^>]*href="([^"]+)"[^>]*>([^<]+)</a>`)
	codeTag    = regexp.MustCompile(`(?i)<code>([^<]+)</code>`)
	preTag     = regexp.MustCompile(`(?i)<pre>([^<]+)</pre>`)
	anyTag     = regexp.MustCompile(`<[^>]+>`)
	// ruleLine is a line of only dashes, or another such character. Markdown would read it
	// as a rule, or as making a heading of the line above, and drop it.
	ruleLine = regexp.MustCompile(`(>\s*)(-[- \t]*|=+|\*[* \t]*|_[_ \t]*)(\s*(?:<|$))`)
	// paragraphBreak is the gap between two paragraphs.
	paragraphBreak = regexp.MustCompile(`(?i)</p>\s*<p(?:\s[^>]*)?>`)
	blockEndTag    = regexp.MustCompile(`(?i)^<(?:br\b|/(?:p|div|li|tr|h[1-6]|blockquote|pre|table|ul|ol)\b)`)
	// blockEnd is a line break or the end of a block, with the newline after it.
	blockEnd      = regexp.MustCompile(`(?i)<(?:br|/(?:p|div|li|tr|h[1-6]|blockquote|pre|table|ul|ol))\b[^>]*>(?:\r?\n)?`)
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
