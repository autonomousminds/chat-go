package gchat

import (
	"regexp"
	"strings"

	"github.com/autonomousminds/chat-go/internal/codefence"
	"github.com/autonomousminds/chat-go/internal/emphasis"
	"github.com/autonomousminds/chat-go/markdown"
)

// Google Chat text formatting is close to Slack's: *bold*, _italic_,
// ~strike~, `code`, ```blocks``` and <url|label> links.
//
// See https://developers.google.com/workspace/chat/format-messages

// maxParseLength is the longest incoming text read as Markdown; longer text
// is kept as one plain text node.
const maxParseLength = 16 << 10

// ParseMessage reads Google Chat message text as a Markdown tree: *bold*
// and ~strike~ become strong and delete nodes, and asterisks and tildes
// Google Chat does not format, such as in 2 * 3 or in code, stay text.
func ParseMessage(text string) *markdown.Root {
	if len(text) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(text)))
	}
	return markdown.Parse(ToMarkdown(text))
}

// ToMarkdown converts Google Chat text to CommonMark: it doubles the markers
// of *bold* and ~strike~, puts code fences on lines of their own, since
// Google Chat takes all that is between them as code, and escapes what is
// only text there: lines of dashes, number signs, backslashes and entities.
// A <url|label> link becomes a Markdown link. Italic and inline code are the
// same in both.
func ToMarkdown(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return codefence.EscapeRules(codefence.Normalize(text, doubleMarkers))
}

// doubleMarkers doubles the markers of *bold* and ~strike~ in text and
// escapes the backslashes and entities that Markdown would read, except in
// inline code and in the fences that Normalize leaves alone, those in a quote.
// It writes labelled links as Markdown. Nothing in a URL is changed.
func doubleMarkers(text string) string {
	mask := func(s string) string { return strings.Repeat("x", len(s)) }
	same := func(s string) string { return s }
	escape := func(s string) string {
		return entity.ReplaceAllString(codefence.EscapeBackslashes(s), `\$0`)
	}
	text = codefence.MapText(text, func(s string) string { return codefence.MapURLs(s, same, escape) }, same)
	text = convertLinks(text, codefence.MapText(text, same, mask))
	masked := codefence.MapText(text, func(s string) string { return codefence.MapURLs(s, mask, same) }, mask)
	markers := map[int]bool{}
	emphasis.Find(masked, '*', `_*\`, "_*", markers)
	emphasis.Find(masked, '~', "~", "~", markers)
	return emphasis.Double(text, markers)
}

// convertLinks rewrites the <url|label> links of text as Markdown links.
// masked is text with its code hidden: a link inside code is text, while one
// around code is a link.
func convertLinks(text, masked string) string {
	same := func(s string) string { return s }
	var out strings.Builder
	done := 0
	for _, m := range labelledLink.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[0], m[1]
		if masked[start] != text[start] || masked[end-1] != '>' {
			continue
		}
		out.WriteString(text[done:start])
		if text[start] == '!' {
			out.WriteString(`\!`) // or the link would be an image
		}
		url, label := text[m[2]:m[3]], text[m[4]:m[5]]
		out.WriteString("[" + codefence.MapText(label, brackets.Replace, same) + "](<" + entity.ReplaceAllString(url, `\$0`) + ">)")
		done = end
	}
	out.WriteString(text[done:])
	return out.String()
}

var (
	labelledLink = regexp.MustCompile(`!?<((?:https?://|mailto:|tel:)[^\s<>|]+)\|([^<>\n]+)>`)
	brackets     = strings.NewReplacer("[", `\[`, "]", `\]`)
)

// entity matches what Markdown reads as a character reference.
var entity = regexp.MustCompile(`&(?:#[0-9]+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);`)

// RenderMarkdown renders a Markdown tree as Google Chat text.
func RenderMarkdown(root *markdown.Root) string {
	return renderMarkdown(root, func(s string) string { return s })
}

// renderMarkdown is RenderMarkdown with cell applied to the text of table
// cells before their columns are lined up.
func renderMarkdown(root *markdown.Root, cell func(string) string) string {
	r := textRenderer{cell}
	return markdown.RenderBlocks(root, r.node)
}

type textRenderer struct{ cell func(string) string }

func (r textRenderer) node(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Strong:
		return mark(markdown.RenderChildren(n, r.node), "*")
	case *markdown.Emphasis:
		return mark(markdown.RenderChildren(n, r.node), "_")
	case *markdown.Delete:
		return mark(markdown.RenderChildren(n, r.node), "~")
	case *markdown.InlineCode:
		return "`" + n.Value + "`"
	case *markdown.Code:
		return codeFence + "\n" + n.Value + "\n" + codeFence
	case *markdown.Link:
		return renderLink(n.URL, markdown.RenderChildren(n, r.node))
	case *markdown.Image:
		return renderLink(n.URL, n.Alt)
	case *markdown.Blockquote:
		return markdown.RenderBlockquote(n, r.node, ">")
	case *markdown.List:
		return markdown.RenderList(n, r.node, markdown.ListStyle{Bullet: "•"})
	case *markdown.Break:
		return "\n"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return codeFence + "\n" + r.grid(n) + "\n" + codeFence
	}
	return markdown.RenderChildren(n, r.node)
}

// grid draws a table with its columns lined up.
func (r textRenderer) grid(t *markdown.Table) string {
	rows := make([][]string, len(t.Children))
	for i, row := range t.Children {
		for _, c := range markdown.Children(row) {
			rows[i] = append(rows[i], r.cell(markdown.PlainText(c)))
		}
	}
	if len(rows) == 0 {
		return ""
	}
	return markdown.GridASCII(rows[0], rows[1:])
}

// mark puts marker around each line of text, since Google Chat formats
// nothing that goes on over a line break.
func mark(text, marker string) string {
	lines := strings.Split(text, "\n")
	if len(lines) == 1 {
		return marker + text + marker
	}
	for i, line := range lines {
		if core := strings.TrimSpace(line); core != "" {
			lines[i] = marker + core + marker
		}
	}
	return strings.Join(lines, "\n")
}

// renderLink writes a link as its bare URL when the label adds nothing,
// which Google Chat links by itself, and as <url|label> otherwise. A mailto:
// or tel: link labelled with its address or number is written bare too. A
// label that would end the link early goes before the URL instead.
func renderLink(url, label string) string {
	if label == url || label == "" {
		return url
	}
	for _, scheme := range []string{"mailto:", "tel:"} {
		if bare, ok := strings.CutPrefix(url, scheme); ok && bare == label {
			return bare
		}
	}
	if strings.ContainsAny(label, "<>|\n") {
		return label + " (" + url + ")"
	}
	return "<" + linkURL.Replace(url) + "|" + label + ">"
}

// linkURL percent-encodes the characters that would end a link's URL.
var linkURL = strings.NewReplacer("|", "%7C", ">", "%3E", "<", "%3C", " ", "%20")

const codeFence = "```"
