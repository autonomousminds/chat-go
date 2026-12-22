// Package mdcard renders cards and finds mentions for platforms whose
// messages are Markdown documents, such as issue trackers: GitHub, GitLab
// and Linear comments.
package mdcard

import (
	"regexp"
	"slices"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// Render renders a card as Markdown: a bold title, its elements separated
// by blank lines, buttons as bold labels (a comment cannot be clicked) and
// link buttons as links. Labels and values are escaped, except for emoji
// placeholders; Text content is Markdown and passes through. escapeURL
// escapes link and image URLs; when nil, only what would end the link early
// is escaped.
func Render(c *card.Card, escapeURL func(string) string) string {
	if escapeURL == nil {
		escapeURL = escapeLinkURL
	}
	var lines []string
	if c.Title != "" {
		lines = append(lines, "**"+escape(c.Title)+"**")
	}
	if c.Subtitle != "" {
		if len(lines) > 0 {
			lines[0] += hardBreak
		}
		lines = append(lines, escape(c.Subtitle))
	}
	if len(lines) > 0 && (c.ImageURL != "" || len(c.Children) > 0) {
		lines = append(lines, "")
	}
	if c.ImageURL != "" {
		lines = append(lines, "![]("+escapeURL(c.ImageURL)+")", "")
	}
	for i, child := range c.Children {
		childLines := renderChild(child, escapeURL)
		if len(childLines) == 0 {
			continue
		}
		lines = append(lines, childLines...)
		if i < len(c.Children)-1 {
			lines = append(lines, "")
		}
	}
	return strings.Join(lines, "\n")
}

// MentionsUser reports whether a Markdown document @-mentions userName or
// userID outside code, block quotes and raw HTML.
func MentionsUser(root *markdown.Root, userName, userID string) bool {
	return mentions(root, `(?:$|[^\w-])`, userName, userID)
}

// MentionsGitLabUser is MentionsUser for GitLab, where a name goes on after a
// dot or a slash: "@milo.smith" is another user and "@milo/backend" a group.
func MentionsGitLabUser(root *markdown.Root, userName string) bool {
	return mentions(root, `(?:$|[^\w./-]|[./](?:$|\W))`, userName)
}

// mentions reports whether root mentions one of names, followed by what the
// regular expression end matches.
func mentions(root *markdown.Root, end string, names ...string) bool {
	text := mentionableText(root)
	for _, name := range names {
		if name == "" {
			continue
		}
		if regexp.MustCompile(`(?i)(?:^|\W)@` + regexp.QuoteMeta(name) + end).MatchString(text) {
			return true
		}
	}
	return false
}

// hardBreak ends a line that the next one must not run on from. GitLab, as
// CommonMark says, shows a plain newline as a space.
const hardBreak = "  "

func renderChild(child card.Child, escapeURL func(string) string) []string {
	switch c := child.(type) {
	case card.Text:
		switch c.Style {
		case card.Bold:
			return []string{"**" + c.Content + "**"}
		case card.Muted:
			return []string{"_" + c.Content + "_"}
		}
		return []string{c.Content}
	case card.Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = "**" + escape(f.Label) + ":** " + escape(f.Value)
			if i < len(c)-1 {
				lines[i] += hardBreak
			}
		}
		return lines
	case card.Actions:
		var labels []string
		for _, action := range c {
			if l, ok := actionLabel(action, escapeURL); ok {
				labels = append(labels, l)
			}
		}
		return []string{strings.Join(labels, " • ")}
	case card.Section:
		var lines []string
		afterBlock := false
		for _, item := range c {
			itemLines := renderChild(item, escapeURL)
			if len(itemLines) == 0 {
				continue
			}
			block := isBlock(item)
			if len(lines) > 0 {
				if block || afterBlock {
					lines = append(lines, "")
				} else {
					lines[len(lines)-1] += hardBreak
				}
			}
			lines = append(lines, itemLines...)
			afterBlock = block
		}
		return lines
	case card.Image:
		return []string{"![" + escape(c.Alt) + "](" + escapeURL(c.URL) + ")"}
	case card.Link:
		return []string{"[" + escape(c.Label) + "](" + escapeURL(c.URL) + ")"}
	case card.Divider:
		return []string{"---"}
	case card.Table:
		return gfmTable(c)
	case card.Chart:
		return chartTable(c)
	}
	if text := card.ChildFallbackText(child); text != "" {
		return []string{text}
	}
	return nil
}

// isBlock reports whether a child needs a blank line on either side: right
// under text a rule would make that text a heading, and text right under a
// table or list would be one more row or part of the last item. A chart is
// written as a table.
func isBlock(child card.Child) bool {
	switch c := child.(type) {
	case card.Divider, card.Table, card.Chart, card.Section:
		return true
	case card.Text:
		return blockText.MatchString(c.Content)
	}
	return false
}

// blockText matches Markdown that may be more than a line of text: several
// lines, a list item or a quote.
var blockText = regexp.MustCompile(`\n|^ {0,3}(?:>|(?:[-*+]|\d+[.)])\s)`)

// actionLabel is how an action reads in a comment: a link for a link
// button, the bold label of anything else.
func actionLabel(a card.Action, escapeURL func(string) string) (string, bool) {
	var label string
	switch a := a.(type) {
	case card.LinkButton:
		return "[" + escape(a.Label) + "](" + escapeURL(a.URL) + ")", true
	case card.Button:
		label = a.Label
	case card.Select:
		label = a.Label
	case card.RadioSelect:
		label = a.Label
	case card.Checkboxes:
		label = a.Label
	case card.MultiSelect:
		label = a.Label
	default:
		return "", false
	}
	return "**[" + escape(label) + "]**", true
}

// gfmTable renders a table as GitHub Flavored Markdown.
func gfmTable(t card.Table) []string {
	row := func(cells []string) string {
		escaped := make([]string, len(cells))
		for i, c := range cells {
			escaped[i] = tableCell.Replace(c)
		}
		return "| " + strings.Join(escaped, " | ") + " |"
	}
	rule := make([]string, len(t.Headers))
	for i := range rule {
		rule[i] = "---"
	}
	lines := []string{row(t.Headers), row(rule)}
	for _, r := range t.Rows {
		lines = append(lines, row(r))
	}
	return lines
}

// chartTable renders a chart as its title over a table of its data. The outer
// pipes keep an empty first header, of a chart without an XLabel, a cell.
func chartTable(c card.Chart) []string {
	var lines []string
	if c.Title != "" {
		lines = append(lines, escape(c.Title), "")
	}
	data := strings.TrimPrefix(card.ChartFallbackText(escapeCells(c)), c.Title+"\n")
	for row := range strings.SplitSeq(data, "\n") {
		lines = append(lines, "| "+row+" |")
	}
	return lines
}

// escapeCells returns c with its names and labels escaped as table cells.
func escapeCells(c card.Chart) card.Chart {
	points := func(ps []card.Point) []card.Point {
		out := slices.Clone(ps)
		for i := range out {
			out[i].Label = tableCell.Replace(out[i].Label)
		}
		return out
	}
	c.XLabel = tableCell.Replace(c.XLabel)
	c.Segments = points(c.Segments)
	c.Categories = slices.Clone(c.Categories)
	for i, category := range c.Categories {
		c.Categories[i] = tableCell.Replace(category)
	}
	c.Series = slices.Clone(c.Series)
	for i, s := range c.Series {
		c.Series[i] = card.Series{Name: tableCell.Replace(s.Name), Data: points(s.Data)}
	}
	return c
}

var tableCell = strings.NewReplacer(`\`, `\\`, `|`, `\|`, "\r\n", " ", "\r", " ", "\n", " ")

// escapeLinkURL escapes the characters that end a link's URL: spaces, angle
// brackets and unbalanced parentheses.
func escapeLinkURL(u string) string {
	u = linkSpecial.Replace(u)
	if strings.Count(u, "(") != strings.Count(u, ")") {
		u = parentheses.Replace(u)
	}
	return u
}

var (
	linkSpecial = strings.NewReplacer(" ", "%20", "\n", "%0A", "\r", "%0D", "<", "%3C", ">", "%3E")
	parentheses = strings.NewReplacer("(", "%28", ")", "%29")
)

// escape makes text literal in Markdown and leaves emoji placeholders as
// they are, for the adapter to replace. A slash that starts a line is
// escaped too, as GitLab would run "/close" there as a quick action.
func escape(s string) string {
	return special.ReplaceAllStringFunc(s, func(m string) string {
		if len(m) > 1 {
			return m
		}
		return `\` + m
	})
}

var special = regexp.MustCompile("\\{\\{emoji:[^{}]+\\}\\}|[\\\\*_\\[\\]<`]|(?m:^/)")

// mentionableText is a document's text without code, quotes and HTML,
// which still separate their neighbours.
func mentionableText(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Code, *markdown.InlineCode, *markdown.Blockquote, *markdown.HTML:
		return " "
	case *markdown.Break:
		return "\n"
	case *markdown.Text:
		return n.Value
	}
	if _, ok := n.(markdown.Parent); !ok {
		return " "
	}
	children := markdown.Children(n)
	sep := "\n"
	switch n.(type) {
	case *markdown.Paragraph, *markdown.Heading, *markdown.Emphasis, *markdown.Strong,
		*markdown.Delete, *markdown.Link, *markdown.TableCell:
		sep = ""
	}
	parts := make([]string, len(children))
	for i, c := range children {
		parts[i] = mentionableText(c)
	}
	return strings.Join(parts, sep)
}
