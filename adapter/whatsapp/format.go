package whatsapp

import (
	"github.com/autonomousminds/chat-go/internal/wamarkup"
	"github.com/autonomousminds/chat-go/markdown"
)

// ParseMessage reads the text of an incoming WhatsApp message as a Markdown
// tree: *bold* becomes strong and ~strike~ becomes deleted text, and code
// fences are moved onto their own lines so the first line of code is kept.
func ParseMessage(text string) *markdown.Root { return wamarkup.Parse(text) }

// ToMarkdown converts WhatsApp markup to standard Markdown.
func ToMarkdown(text string) string { return wamarkup.ToMarkdown(text) }

// RenderMarkdown renders a Markdown tree as WhatsApp markup. Headings
// become bold lines, rules a line of "━━━" and tables monospace blocks.
func RenderMarkdown(root *markdown.Root) string { return wamarkup.Render(root) }
