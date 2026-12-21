package slack

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// A Block is a Block Kit block as a JSON object. Block Kit is large and
// keeps growing, so the adapter builds and passes through blocks as plain
// JSON objects rather than a type per block.
type Block = map[string]any

// CardToBlocks renders a card as Block Kit blocks. Content that exceeds a
// Slack limit is cut to fit; a table or chart that Slack cannot show
// natively is drawn as text in a code block.
func CardToBlocks(c *card.Card, emoji *chat.EmojiResolver) ([]Block, error) {
	r := &blockRenderer{emoji: emoji}
	var blocks []Block
	if c.Title != "" {
		blocks = append(blocks, Block{
			"type": "header",
			"text": plainText(truncate(r.convertEmoji(c.Title), headerTextMax), true),
		})
	}
	if c.Subtitle != "" {
		blocks = append(blocks, Block{
			"type":     "context",
			"elements": []any{mrkdwnText(truncateMrkdwn(r.convertEmoji(c.Subtitle), textObjectMax))},
		})
	}
	if c.ImageURL != "" {
		alt := "Card image"
		if c.Title != "" {
			alt = truncate(c.Title, imageAltMax)
		}
		blocks = append(blocks, Block{"type": "image", "image_url": c.ImageURL, "alt_text": alt})
	}
	for _, child := range c.Children {
		b, err := r.child(child)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, b...)
	}
	return blocks, nil
}

// blockRenderer tracks the native blocks a message has used: Slack allows
// one table and two charts per message.
type blockRenderer struct {
	emoji     *chat.EmojiResolver
	usedTable bool
	charts    int
}

func (r *blockRenderer) child(child card.Child) ([]Block, error) {
	switch c := child.(type) {
	case card.Text:
		return []Block{r.text(c)}, nil
	case card.Image:
		alt := "Image"
		if c.Alt != "" {
			alt = truncate(c.Alt, imageAltMax)
		}
		return []Block{{"type": "image", "image_url": c.URL, "alt_text": alt}}, nil
	case card.Divider:
		return []Block{{"type": "divider"}}, nil
	case card.Actions:
		b, err := r.actions(c)
		if err != nil {
			return nil, err
		}
		return []Block{b}, nil
	case card.Section:
		var blocks []Block
		for _, cc := range c {
			b, err := r.child(cc)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, b...)
		}
		return blocks, nil
	case card.Fields:
		return []Block{r.fields(c)}, nil
	case card.Link:
		budget := sectionTextMax - textLen(c.URL) - 3
		label := truncateMrkdwn(r.convertEmoji(c.Label), budget)
		return []Block{section("<" + c.URL + "|" + label + ">")}, nil
	case card.Table:
		return []Block{r.table(c)}, nil
	case card.Chart:
		return []Block{r.chart(c)}, nil
	case card.TextInput:
		// An input block: its text reaches the handler of a button pressed
		// on the message, in the action's Values.
		b, err := r.modalChild(c)
		if err != nil {
			return nil, err
		}
		return []Block{b}, nil
	}
	if text := card.ChildFallbackText(child); text != "" {
		return []Block{section(truncateMrkdwn(text, sectionTextMax))}, nil
	}
	return nil, nil
}

func (r *blockRenderer) text(t card.Text) Block {
	text := markdownBoldToMrkdwn(r.convertEmoji(t.Content))
	switch t.Style {
	case card.Muted:
		// Slack has no muted text; a context block is the closest.
		return Block{"type": "context", "elements": []any{mrkdwnText(truncateMrkdwn(text, textObjectMax))}}
	case card.Bold:
		return section("*" + truncateMrkdwn(text, sectionTextMax-2) + "*")
	}
	return section(truncateMrkdwn(text, sectionTextMax))
}

func (r *blockRenderer) actions(a card.Actions) (Block, error) {
	elements := make([]any, 0, len(a))
	for _, action := range a {
		var el Block
		var err error
		switch c := action.(type) {
		case card.Button:
			el, err = r.button(c)
		case card.LinkButton:
			el, err = r.linkButton(c)
		case card.Select:
			el = r.staticSelect(c)
		case card.RadioSelect:
			el = r.radioButtons(c)
		case card.Checkboxes:
			el, err = multiChoice("checkboxes", c.ID, c.Options, c.InitialOptions, checkboxOptionsMax, "mrkdwn")
		case card.MultiSelect:
			el, err = multiChoice("multi_static_select", c.ID, c.Options, c.InitialOptions, menuOptionsMax, "plain_text")
			if err == nil {
				setPlaceholder(el, c.Placeholder)
				if c.MaxSelectedItems > 0 {
					el["max_selected_items"] = c.MaxSelectedItems
				}
			}
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		elements = append(elements, el)
	}
	return Block{"type": "actions", "elements": elements}, nil
}

func (r *blockRenderer) button(b card.Button) (Block, error) {
	el := Block{
		"type":      "button",
		"text":      plainText(truncate(r.convertEmoji(b.Label), buttonTextMax), true),
		"action_id": b.ID,
	}
	if b.Value != "" {
		el["value"] = b.Value
	}
	if s := buttonStyle(b.Style); s != "" {
		el["style"] = s
	}
	if err := setVisibleTo(el, b.VisibleTo); err != nil {
		return nil, err
	}
	return el, nil
}

func (r *blockRenderer) linkButton(b card.LinkButton) (Block, error) {
	id := b.ID
	if id == "" {
		id = "link-" + truncateBytes(b.URL, 200)
	}
	el := Block{
		"type":      "button",
		"text":      plainText(truncate(r.convertEmoji(b.Label), buttonTextMax), true),
		"action_id": id,
		"url":       b.URL,
	}
	if s := buttonStyle(b.Style); s != "" {
		el["style"] = s
	}
	if err := setVisibleTo(el, b.VisibleTo); err != nil {
		return nil, err
	}
	return el, nil
}

func (r *blockRenderer) staticSelect(s card.Select) Block {
	options := make([]Block, len(s.Options))
	for i, o := range s.Options {
		options[i] = r.option(o, false)
	}
	el := Block{"type": "static_select", "action_id": s.ID}
	setStaticOptions(el, options)
	if s.Placeholder != "" {
		el["placeholder"] = plainText(truncate(r.convertEmoji(s.Placeholder), placeholderMax), false)
	}
	if o := findOption(options, s.InitialOption); o != nil {
		el["initial_option"] = o
	}
	return el
}

func (r *blockRenderer) radioButtons(s card.RadioSelect) Block {
	opts := s.Options[:min(len(s.Options), radioOptionsMax)]
	options := make([]Block, len(opts))
	for i, o := range opts {
		options[i] = r.option(o, true)
	}
	el := Block{"type": "radio_buttons", "action_id": s.ID, "options": options}
	if o := findOption(options, s.InitialOption); o != nil {
		el["initial_option"] = o
	}
	return el
}

// option renders a select option, with mrkdwn text for radio buttons and
// checkboxes and plain text for menus.
func (r *blockRenderer) option(o card.Option, mrkdwn bool) Block {
	text := func(s string) map[string]any {
		if mrkdwn {
			return mrkdwnText(truncateMrkdwn(r.convertEmoji(s), optionTextMax))
		}
		return plainText(truncate(r.convertEmoji(s), optionTextMax), false)
	}
	opt := Block{"text": text(o.Label), "value": o.Value}
	if o.Description != "" {
		opt["description"] = text(o.Description)
	}
	return opt
}

func (r *blockRenderer) fields(f card.Fields) Block {
	// Leave room for the * pair around the label and the line break.
	const budget = fieldTextMax - 3
	fields := make([]any, len(f))
	for i, field := range f {
		rawLabel := markdownBoldToMrkdwn(r.convertEmoji(field.Label))
		rawValue := markdownBoldToMrkdwn(r.convertEmoji(field.Value))
		reserve := min(textLen(rawValue), budget/2)
		label := truncateMrkdwn(rawLabel, budget-reserve)
		value := truncateMrkdwn(rawValue, budget-textLen(label))
		fields[i] = mrkdwnText("*" + label + "*\n" + value)
	}
	return Block{"type": "section", "fields": fields}
}

// table renders a data_table block (paginated and sortable), a table block
// for a header-only table, or text in a code block for a table beyond
// Slack's limits or after the message's first table.
func (r *blockRenderer) table(t card.Table) Block {
	chars := 0
	for _, h := range t.Headers {
		chars += textLen(h)
	}
	for _, row := range t.Rows {
		for _, cell := range row {
			chars += textLen(cell)
		}
	}
	if r.usedTable || len(t.Rows) > tableRowsMax || len(t.Headers) > tableColumnsMax || chars > tableCharsMax {
		return asciiBlock(markdown.GridASCII(t.Headers, t.Rows))
	}
	r.usedTable = true
	cell := func(s string) Block {
		s = r.convertEmoji(s)
		if s == "" {
			s = " "
		}
		return Block{"type": "raw_text", "text": s}
	}
	header := make([]Block, len(t.Headers))
	for i, h := range t.Headers {
		header[i] = cell(h)
	}
	if len(t.Rows) == 0 {
		// A data table needs a header row and at least one data row.
		return Block{"type": "table", "rows": [][]Block{header}}
	}
	rows := [][]Block{header}
	for _, row := range t.Rows {
		cells := make([]Block, len(row))
		for i, c := range row {
			cells[i] = cell(c)
		}
		rows = append(rows, cells)
	}
	caption := t.Caption
	if caption == "" {
		caption = "Table"
	}
	b := Block{"type": "data_table", "caption": r.convertEmoji(caption), "rows": rows}
	if t.PageSize != 0 {
		b["page_size"] = max(1, min(tablePageSizeMax, t.PageSize))
	}
	return b
}

// chart renders a data_visualization block, or the chart's data as text in
// a code block when Slack would reject the chart: it refuses invalid charts
// rather than cutting them down.
func (r *blockRenderer) chart(c card.Chart) Block {
	if r.charts < chartsPerMessageMax {
		if b := r.dataVisualization(c); b != nil {
			r.charts++
			return b
		}
	}
	return asciiBlock(card.ChartFallbackText(c))
}

func (r *blockRenderer) dataVisualization(c card.Chart) Block {
	title := r.convertEmoji(c.Title)
	if n := textLen(title); n == 0 || n > chartTitleMax {
		return nil
	}
	if c.Kind == card.Pie {
		if len(c.Segments) == 0 || len(c.Segments) > chartSegmentsMax {
			return nil
		}
		segments := make([]Block, len(c.Segments))
		for i, s := range c.Segments {
			if !validChartLabel(s.Label) || s.Value <= 0 {
				return nil
			}
			segments[i] = Block{"label": s.Label, "value": s.Value}
		}
		return Block{"type": "data_visualization", "title": title, "chart": Block{"type": "pie", "segments": segments}}
	}
	if len(c.Categories) == 0 || len(c.Categories) > chartDataPointsMax || hasDuplicates(c.Categories) ||
		len(c.Series) == 0 || len(c.Series) > chartSeriesMax ||
		textLen(c.XLabel) > chartTitleMax || textLen(c.YLabel) > chartTitleMax {
		return nil
	}
	names := make([]string, len(c.Series))
	for i, s := range c.Series {
		names[i] = s.Name
	}
	if hasDuplicates(names) {
		return nil
	}
	for _, label := range append(slices.Clone(c.Categories), names...) {
		if !validChartLabel(label) {
			return nil
		}
	}
	// Each series needs one point per category, in category order.
	series := make([]Block, len(c.Series))
	for i, s := range c.Series {
		if len(s.Data) != len(c.Categories) {
			return nil
		}
		byLabel := make(map[string]float64, len(s.Data))
		for _, p := range s.Data {
			byLabel[p.Label] = p.Value
		}
		data := make([]Block, len(c.Categories))
		for j, category := range c.Categories {
			v, ok := byLabel[category]
			if !ok {
				return nil
			}
			data[j] = Block{"label": category, "value": v}
		}
		series[i] = Block{"name": s.Name, "data": data}
	}
	axis := Block{"categories": c.Categories}
	if c.XLabel != "" {
		axis["x_label"] = c.XLabel
	}
	if c.YLabel != "" {
		axis["y_label"] = c.YLabel
	}
	return Block{
		"type":  "data_visualization",
		"title": title,
		"chart": Block{"type": string(c.Kind), "series": series, "axis_config": axis},
	}
}

func (r *blockRenderer) convertEmoji(s string) string { return emojiToSlack(s, r.emoji) }

func section(text string) Block {
	return Block{"type": "section", "text": mrkdwnText(text)}
}

func plainText(text string, emoji bool) map[string]any {
	t := map[string]any{"type": "plain_text", "text": text}
	if emoji {
		t["emoji"] = true
	}
	return t
}

func mrkdwnText(text string) map[string]any {
	return map[string]any{"type": "mrkdwn", "text": text}
}

// asciiBlock wraps text in a code block in a section, cutting the text so
// the section stays within Slack's limit with its closing fence intact.
func asciiBlock(content string) Block {
	const fences = len("```\n\n```")
	return section("```\n" + truncate(content, sectionTextMax-fences) + "\n```")
}

// setStaticOptions sets a menu's options, with a search box on lists
// longer than Slack's ten-option radio groups.
func setStaticOptions(el Block, options []Block) {
	el["options"] = options
	if len(options) > radioOptionsMax {
		el["show_search_input"] = true
	}
}

func findOption(options []Block, value string) Block {
	if value == "" {
		return nil
	}
	for _, o := range options {
		if o["value"] == value {
			return o
		}
	}
	return nil
}

func buttonStyle(s card.ButtonStyle) string {
	switch s {
	case card.Primary, card.Danger:
		return string(s)
	}
	return ""
}

func setVisibleTo(el Block, users []string) error {
	if len(users) == 0 {
		return nil
	}
	var unique []string
	for _, u := range users {
		if !slices.Contains(unique, u) {
			unique = append(unique, u)
		}
	}
	if len(unique) > visibleToMax {
		return fmt.Errorf("slack: a button can be visible to at most %d users, got %d", visibleToMax, len(unique))
	}
	el["visible_to_user_ids"] = unique
	return nil
}

func validChartLabel(label string) bool {
	n := textLen(label)
	return n >= 1 && n <= chartLabelMax
}

func hasDuplicates(values []string) bool {
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		if seen[v] {
			return true
		}
		seen[v] = true
	}
	return false
}

var markdownBoldPattern = regexp.MustCompile(`\*\*(.+?)\*\*`)

// markdownBoldToMrkdwn turns Markdown **bold** into mrkdwn *bold*.
func markdownBoldToMrkdwn(s string) string {
	return markdownBoldPattern.ReplaceAllString(s, "*$1*")
}

// Slack's limits, in characters.
const (
	headerTextMax       = 150
	buttonTextMax       = 75
	sectionTextMax      = 3000
	fieldTextMax        = 2000
	textObjectMax       = 3000
	imageAltMax         = 2000
	optionTextMax       = 75
	placeholderMax      = 150
	radioOptionsMax     = 10
	visibleToMax        = 10 // undocumented; blocks.validate enforces it
	tableRowsMax        = 100
	tableColumnsMax     = 20
	tableCharsMax       = 10_000
	tablePageSizeMax    = 100
	chartTitleMax       = 50
	chartLabelMax       = 20
	chartSegmentsMax    = 12
	chartSeriesMax      = 12
	chartDataPointsMax  = 20
	chartsPerMessageMax = 2 // undocumented; the API enforces it
)

const ellipsis = "…"

// textLen is the length of s as Slack counts it, in UTF-16 code units.
func textLen(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// truncate cuts s to at most max characters, ending with an ellipsis when it
// cuts. It never splits a character.
func truncate(s string, maxLen int) string {
	if textLen(s) <= maxLen {
		return s
	}
	if maxLen <= 0 {
		return ""
	}
	budget := maxLen - 1 // the ellipsis
	n := 0
	for i, r := range s {
		w := utf16.RuneLen(r)
		if n+w > budget {
			return s[:i] + ellipsis
		}
		n += w
	}
	return s + ellipsis
}

// truncateBytes cuts s to at most n bytes without splitting a character.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

var (
	partialEntityPattern = regexp.MustCompile(`&(?:lt?|gt?|a(?:mp?)?)?$`)
	unclosedTokenPattern = regexp.MustCompile(`(?i)<(?:[@#!]|[a-z][a-z\d+.-]*(?::|$))[^>]*$`)
)

// truncateMrkdwn cuts mrkdwn without leaving a partial <…> token or entity,
// and closes an open code fence when the closing fence still fits.
func truncateMrkdwn(s string, maxLen int) string {
	if textLen(s) <= maxLen || maxLen <= 0 {
		return truncate(s, maxLen)
	}
	kept := keepMrkdwnPrefix(s, maxLen)
	const closing = "\n```"
	if !hasOpenFence(kept) || maxLen <= len(closing)+1 {
		return kept + ellipsis
	}
	shorter := keepMrkdwnPrefix(s, maxLen-len(closing))
	if hasOpenFence(shorter) {
		return shorter + ellipsis + closing
	}
	return shorter + ellipsis
}

// keepMrkdwnPrefix is the text a cut to maxLen keeps before its ellipsis.
func keepMrkdwnPrefix(s string, maxLen int) string {
	kept := strings.TrimSuffix(truncate(s, maxLen), ellipsis)
	kept = partialEntityPattern.ReplaceAllString(kept, "")
	return unclosedTokenPattern.ReplaceAllString(kept, "")
}

func hasOpenFence(s string) bool { return strings.Count(s, "```")%2 == 1 }
