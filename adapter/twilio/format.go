package twilio

import (
	"strings"

	"github.com/autonomousminds/chat-go/markdown"
)

// MaxTextLength is the longest message body Twilio sends, in UTF-16 code
// units; longer text is cut.
const MaxTextLength = 1600

// maxParseLength is the longest incoming text read as Markdown; longer text
// is kept as one plain text node.
const maxParseLength = 16 << 10

// ParseMessage reads the text of an incoming message as Markdown.
func ParseMessage(text string) *markdown.Root {
	if len(text) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(text)))
	}
	return markdown.Parse(text)
}

// RenderMarkdown renders a Markdown tree as message text: standard
// Markdown, which reads well as plain text, with tables as monospace blocks.
func RenderMarkdown(root *markdown.Root) string {
	return strings.TrimSpace(markdown.String(root, markdown.StringifyOptions{
		Handlers: map[string]func(*markdown.Writer, markdown.Node) string{
			"table": func(w *markdown.Writer, n markdown.Node) string {
				return w.Node(markdown.CodeBlock(markdown.TableASCII(n.(*markdown.Table)), ""))
			},
		},
	}))
}
