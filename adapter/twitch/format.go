package twitch

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// ParseText reads chat or whisper text as a Markdown tree: one paragraph,
// with its URLs as links. Chat text is never read as Markdown, where emote
// names and "*waves*" would misparse.
func ParseText(text string) *markdown.Root { return plaintext.Parse(text) }

// RenderMarkdown renders a Markdown tree as one line of plain text:
// formatting is dropped, list items get "•" and numbers, links are written
// as "label (url)", table rows as "Header: value" pairs joined by " · ",
// and line breaks become spaces.
func RenderMarkdown(root *markdown.Root) string { return SingleLine(renderer.Render(root)) }

// CardText renders a card as one line of plain text, its parts joined by
// " · ". Twitch chat has no buttons, and a press could not reach the bot,
// so buttons are left out; link buttons and links are written as
// "label: url".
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
	return strings.Join(parts, partSeparator)
}

// SingleLine replaces line breaks, and the white space around them, with
// one space: a chat message is one line.
func SingleLine(s string) string {
	return strings.TrimSpace(lineBreaks.ReplaceAllString(s, " "))
}

// partSeparator joins parts that other platforms put on lines of their own.
const partSeparator = " · "

var (
	lineBreaks = regexp.MustCompile(`\s*[\r\n]\s*`)
	renderer   = &plaintext.Renderer{Table: tableText}
	// cells renders table cells; it is not renderer, which refers to
	// tableText.
	cells = &plaintext.Renderer{}
)

// tableText renders a Markdown table with TableText.
func tableText(t *markdown.Table) string {
	var rows [][]string
	for _, row := range t.Children {
		var texts []string
		for _, cell := range markdown.Children(row) {
			texts = append(texts, cells.Inline(cell))
		}
		rows = append(rows, texts)
	}
	if len(rows) == 0 {
		return ""
	}
	return TableText(rows[0], rows[1:])
}

// TableText renders a table as one line: each row as "Header: value"
// pairs, or the value alone where a column has no header, with empty cells
// left out, and rows joined by " · ".
func TableText(headers []string, rows [][]string) string {
	var out []string
	for _, row := range rows {
		var cells []string
		for i, cell := range row {
			value := strings.TrimSpace(cell)
			if value == "" {
				continue
			}
			if i < len(headers) && strings.TrimSpace(headers[i]) != "" {
				value = strings.TrimSpace(headers[i]) + ": " + value
			}
			cells = append(cells, value)
		}
		if len(cells) > 0 {
			out = append(out, strings.Join(cells, ", "))
		}
	}
	return strings.Join(out, partSeparator)
}

// truncate cuts s to limit characters, ending in "…", at the last space
// when one falls in the second half, so words are not split.
func truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	end := limit - 1
	for i := limit - 1; i >= limit/2 && i > 0; i-- {
		if runes[i] == ' ' {
			end = i
			break
		}
	}
	return strings.TrimRight(string(runes[:end]), " ") + "…"
}

func cardChildText(child card.Child) string {
	switch c := child.(type) {
	case card.Text:
		return c.Content
	case card.Image:
		return c.URL
	case card.Link:
		return labelled(c.Label, c.URL)
	case card.Actions:
		var parts []string
		for _, action := range c {
			if l, ok := action.(card.LinkButton); ok {
				parts = append(parts, labelled(l.Label, l.URL))
			}
		}
		return strings.Join(parts, partSeparator)
	case card.Fields:
		parts := make([]string, len(c))
		for i, f := range c {
			parts[i] = f.Label + ": " + f.Value
		}
		return strings.Join(parts, partSeparator)
	case card.Section:
		var parts []string
		for _, sc := range c {
			if t := cardChildText(sc); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, partSeparator)
	case card.Table:
		return TableText(c.Headers, c.Rows)
	case card.Divider:
		return ""
	}
	return SingleLine(card.ChildFallbackText(child))
}

func labelled(label, url string) string {
	if label == "" || label == url {
		return url
	}
	return label + ": " + url
}
