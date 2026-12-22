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
// Italic and inline code are the same in both.
func ToMarkdown(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return codefence.EscapeRules(codefence.Normalize(text, doubleMarkers))
}

// doubleMarkers doubles the markers of *bold* and ~strike~ in text and
// escapes the backslashes and entities that Markdown would read, except in
// inline code and in the fences that Normalize leaves alone, those in a quote.
// The markers in a URL are part of it.
func doubleMarkers(text string) string {
	mask := func(s string) string { return strings.Repeat("x", len(s)) }
	same := func(s string) string { return s }
	text = codefence.MapText(text, func(s string) string {
		return entity.ReplaceAllString(codefence.EscapeBackslashes(s), `\$0`)
	}, same)
	masked := codefence.MapText(text, func(s string) string {
		return webURL.ReplaceAllStringFunc(s, mask)
	}, mask)
	markers := map[int]bool{}
	emphasis.Find(masked, '*', `_*\`, "_*", markers)
	emphasis.Find(masked, '~', "~", "~", markers)
	return emphasis.Double(text, markers)
}

var (
	// entity matches what Markdown reads as a character reference.
	entity = regexp.MustCompile(`&(?:#[0-9]+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);`)
	// webURL matches a URL without the punctuation or markers after it.
	webURL = regexp.MustCompile(`https?://[^\s<>|]*[^\s<>|*_~.,;:!?'")]`)
)

// RenderMarkdown renders a Markdown tree as Google Chat text.
func RenderMarkdown(root *markdown.Root) string {
	return markdown.RenderBlocks(root, nodeToText)
}

func nodeToText(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Strong:
		return "*" + markdown.RenderChildren(n, nodeToText) + "*"
	case *markdown.Emphasis:
		return "_" + markdown.RenderChildren(n, nodeToText) + "_"
	case *markdown.Delete:
		return "~" + markdown.RenderChildren(n, nodeToText) + "~"
	case *markdown.InlineCode:
		return "`" + n.Value + "`"
	case *markdown.Code:
		return codeFence + "\n" + n.Value + "\n" + codeFence
	case *markdown.Link:
		return renderLink(n.URL, markdown.RenderChildren(n, nodeToText))
	case *markdown.Image:
		return renderLink(n.URL, n.Alt)
	case *markdown.Blockquote:
		return markdown.RenderBlockquote(n, nodeToText, ">")
	case *markdown.List:
		return markdown.RenderList(n, nodeToText, markdown.ListStyle{Bullet: "•"})
	case *markdown.Break:
		return "\n"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return codeFence + "\n" + markdown.TableASCII(n) + "\n" + codeFence
	}
	return markdown.RenderChildren(n, nodeToText)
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
