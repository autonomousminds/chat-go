package twilio

import (
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/internal/textsplit"
	"github.com/autonomousminds/chat-go/internal/wamarkup"
	"github.com/autonomousminds/chat-go/markdown"
)

// MaxTextLength is the longest message body Twilio sends, in UTF-16 code
// units; longer text is sent as several messages.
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
// Markdown, which reads well as plain text, with tables as monospace blocks,
// bare URLs, and no backslashes, which a phone would show.
func RenderMarkdown(root *markdown.Root) string { return plaintext.Markdown(root) }

// parseBody reads the body of a message of thread t, which on WhatsApp has
// WhatsApp's own markup.
func parseBody(t ThreadID, body string) *markdown.Root {
	if t.isWhatsApp() {
		return wamarkup.Parse(body)
	}
	return ParseMessage(body)
}

// plainBody is the plain text of a message body of thread t: SMS has no
// formatting to remove.
func plainBody(t ThreadID, body string) string {
	if t.isWhatsApp() {
		return wamarkup.PlainText(body)
	}
	return body
}

// renderBody renders a Markdown tree for thread t. The emoji placeholders of
// tables are converted with emoji.
func renderBody(t ThreadID, root *markdown.Root, emoji func(string) string) string {
	if t.isWhatsApp() {
		return wamarkup.RenderEmoji(root, emoji)
	}
	return RenderMarkdown(plaintext.ReplaceInTables(root, emoji))
}

// splitBody splits text for thread t into messages of at most MaxTextLength.
func splitBody(t ThreadID, text string) []string {
	if t.isWhatsApp() {
		return wamarkup.Split(text, MaxTextLength)
	}
	return textsplit.UTF16(text, MaxTextLength)
}
