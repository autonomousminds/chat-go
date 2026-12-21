package x

import (
	"regexp"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// ParseText reads the text of a post or DM as a Markdown tree. X text is
// plain, so it is not parsed as Markdown, where "#topic" would become a
// heading and "2 * 3 * 4" emphasis: each block between blank lines becomes
// a paragraph, keeping its line breaks, and URLs become links.
func ParseText(text string) *markdown.Root {
	return plaintext.Parse(blockSeparator.Split(text, -1)...)
}

// RenderMarkdown renders a Markdown tree as plain text for X: formatting is
// dropped, lists get "•" and numbers, block quotes become their paragraphs,
// tables are drawn in ASCII, code blocks lose their fences and links are
// written as "label (url)". Blocks that render to nothing are left out.
func RenderMarkdown(root *markdown.Root) string { return renderer.Render(root) }

// CardText renders a card as plain text. X has no interactive cards, and a
// button press could not reach the bot, so buttons are left out; link
// buttons and links are written as "label: url".
func CardText(c *card.Card) string {
	var parts []string
	if c.Title != "" {
		parts = append(parts, c.Title)
	}
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if t := cardChildText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

var (
	blockSeparator = regexp.MustCompile(`\n{2,}`)
	renderer       = &plaintext.Renderer{
		Code:          func(c *markdown.Code) string { return trimBlankLines(c.Value) },
		ThematicBreak: "---",
	}
)

// trimBlankLines drops blank lines from the start and end of a code block.
func trimBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	start, end := 0, len(lines)
	for start < end && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[start:end], "\n")
}

func cardChildText(child card.Child) string {
	switch c := child.(type) {
	case card.Text:
		return c.Content
	case card.Image:
		return c.URL
	case card.Divider:
		return "---"
	case card.Link:
		return labelled(c.Label, c.URL)
	case card.Actions:
		var lines []string
		for _, action := range c {
			if l, ok := action.(card.LinkButton); ok {
				lines = append(lines, labelled(l.Label, l.URL))
			}
		}
		return strings.Join(lines, "\n")
	case card.Section:
		var lines []string
		for _, sc := range c {
			if t := cardChildText(sc); t != "" {
				lines = append(lines, t)
			}
		}
		return strings.Join(lines, "\n")
	}
	return card.ChildFallbackText(child)
}

func labelled(label, url string) string {
	if label == "" || label == url {
		return url
	}
	return label + ": " + url
}
