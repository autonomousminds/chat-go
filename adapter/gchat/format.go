package gchat

import (
	"strings"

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

// ToMarkdown converts Google Chat text to CommonMark by doubling the
// markers of *bold* and ~strike~. Italic and code are the same in both.
func ToMarkdown(text string) string {
	masked := []byte(text)
	for i := 0; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		fence := strings.HasPrefix(text[i:], codeFence)
		var end int
		if fence {
			end = codeFenceEnd(text, i)
		} else {
			end = inlineCodeEnd(text, i)
		}
		if end < 0 {
			if fence {
				i += len(codeFence)
			} else {
				i++
			}
			continue
		}
		for j := i; j < end; j++ {
			masked[j] = 'x'
		}
		i = end
	}
	markers := map[int]bool{}
	emphasis.Find(string(masked), '*', `_*\`, "_*", markers)
	emphasis.Find(string(masked), '~', "~", "~", markers)
	return emphasis.Double(text, markers)
}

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
	return "<" + url + "|" + label + ">"
}

const codeFence = "```"

// codeFenceEnd returns the index just past the fence that closes the code
// block opened at i, or -1.
func codeFenceEnd(s string, i int) int {
	end := strings.Index(s[i+len(codeFence):], codeFence)
	if end < 0 {
		return -1
	}
	return i + 2*len(codeFence) + end
}

// inlineCodeEnd returns the index just past the ` that closes the span
// opened at i, or -1. Code spans never cross lines.
func inlineCodeEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '`':
			return j + 1
		case '\n', '\r':
			return -1
		}
	}
	return -1
}
