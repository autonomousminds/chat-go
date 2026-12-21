package card

import (
	"strconv"
	"strings"

	"github.com/autonomousminds/chat-go/markdown"
)

// FallbackText renders c as Markdown text, for notifications and for
// platforms without cards. Interactive elements are left out.
func FallbackText(c *Card) string {
	var parts []string
	if c.Title != "" {
		parts = append(parts, "**"+c.Title+"**")
	}
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if t := ChildFallbackText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// ChildFallbackText renders one card element as text, or returns "" for
// elements with no text of their own, such as images and buttons.
func ChildFallbackText(child Child) string {
	switch c := child.(type) {
	case Text:
		return c.Content
	case Link:
		return c.Label + " (" + c.URL + ")"
	case Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = f.Label + ": " + f.Value
		}
		return strings.Join(lines, "\n")
	case Table:
		return markdown.GridASCII(c.Headers, c.Rows)
	case Chart:
		return ChartFallbackText(c)
	case TextInput:
		return c.Label
	case Section:
		var lines []string
		for _, sc := range c {
			if t := ChildFallbackText(sc); t != "" {
				lines = append(lines, t)
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

// ChartFallbackText renders a chart as its title followed by its data as a
// table.
func ChartFallbackText(c Chart) string {
	if c.Kind == Pie {
		rows := make([][]string, len(c.Segments))
		for i, s := range c.Segments {
			rows[i] = []string{s.Label, formatNumber(s.Value)}
		}
		return c.Title + "\n" + markdown.GridASCII([]string{"Label", "Value"}, rows)
	}
	headers := []string{c.XLabel}
	for _, s := range c.Series {
		headers = append(headers, s.Name)
	}
	rows := make([][]string, len(c.Categories))
	for i, cat := range c.Categories {
		row := []string{cat}
		for _, s := range c.Series {
			v := ""
			for _, p := range s.Data {
				if p.Label == cat {
					v = formatNumber(p.Value)
					break
				}
			}
			row = append(row, v)
		}
		rows[i] = row
	}
	return c.Title + "\n" + markdown.GridASCII(headers, rows)
}

// formatNumber writes v as JavaScript's String(v) does for ordinary numbers.
func formatNumber(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
