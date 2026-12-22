package slack

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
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
			alt = truncate(r.convertEmoji(c.Title), imageAltMax)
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
		return r.text(c), nil
	case card.Image:
		alt := "Image"
		if c.Alt != "" {
			alt = truncate(r.convertEmoji(c.Alt), imageAltMax)
		}
		return []Block{{"type": "image", "image_url": c.URL, "alt_text": alt}}, nil
	case card.Divider:
		return []Block{{"type": "divider"}}, nil
	case card.Actions:
		return r.actions(c)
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
		return r.fields(c), nil
	case card.Link:
		link := mrkdwnLink(c.URL, r.convertEmoji(c.Label))
		if textLen(link) > sectionTextMax {
			budget := sectionTextMax - textLen(mrkdwnLink(c.URL, "")) - len("|")
			address, label, _ := strings.Cut(strings.TrimSuffix(link, ">"), "|")
			link = address + "|" + truncateMrkdwn(label, budget) + ">"
		}
		return []Block{section(link)}, nil
	case card.Table:
		return r.table(c), nil
	case card.Chart:
		return []Block{r.chart(c)}, nil
	case card.TextInput:
		// An input block: its text reaches the handler of a button pressed
		// on the message, in the action's Values.
		return r.modalChild(c)
	}
	if text := card.ChildFallbackText(child); text != "" {
		return []Block{section(truncateMrkdwn(r.convertEmoji(text), sectionTextMax))}, nil
	}
	return nil, nil
}

// text renders a text, or nothing for a blank one, which Slack rejects.
func (r *blockRenderer) text(t card.Text) []Block {
	if strings.TrimSpace(t.Content) == "" {
		return nil
	}
	text := r.convertEmoji(t.Content)
	switch t.Style {
	case card.Muted:
		// Slack has no muted text; a context block is the closest.
		return []Block{{"type": "context", "elements": []any{mrkdwnText(truncateMrkdwn(markdownToMrkdwn(text), textObjectMax))}}}
	case card.Bold:
		return []Block{section(boldMrkdwn(stripMarkdownBold(linksToMrkdwn(text)), sectionTextMax))}
	}
	return []Block{section(truncateMrkdwn(markdownToMrkdwn(text), sectionTextMax))}
}

// actions renders interactive elements as actions blocks, as many as it takes:
// Slack limits the elements in a block, and refuses two with one action ID.
func (r *blockRenderer) actions(a card.Actions) ([]Block, error) {
	var blocks []Block
	var elements []any
	used := map[any]bool{} // the action IDs in elements
	flush := func() {
		if len(elements) > 0 {
			blocks = append(blocks, Block{"type": "actions", "elements": elements})
		}
		elements, used = nil, map[any]bool{}
	}
	for _, action := range a {
		var el Block
		var err error
		switch c := action.(type) {
		case card.Button:
			if c.Disabled {
				continue // Slack has no such buttons, and a press would count
			}
			el, err = r.button(c)
		case card.LinkButton:
			el, err = r.linkButton(c)
			// Two buttons may lead to the same address.
			for i := 2; c.ID == "" && err == nil && used[el["action_id"]]; i++ {
				el["action_id"] = linkButtonID(c.URL) + "-" + strconv.Itoa(i)
			}
		case card.Select:
			el, err = r.staticSelect(c)
		case card.RadioSelect:
			el = r.radioButtons(c, "mrkdwn")
		case card.Checkboxes:
			el, err = r.checkboxes(c)
		case card.MultiSelect:
			el, err = r.multiSelect(c)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		id := el["action_id"]
		if len(elements) == actionElementsMax || used[id] {
			flush()
		}
		elements, used[id] = append(elements, el), true
	}
	flush()
	return blocks, nil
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
		id = linkButtonID(b.URL)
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

// linkButtonID is the action ID of a link button that was given none.
func linkButtonID(url string) string { return "link-" + truncateBytes(url, 200) }

func (r *blockRenderer) staticSelect(s card.Select) (Block, error) {
	if len(s.Options) > menuOptionsMax {
		return nil, tooManyOptions("static_select", s.ID, len(s.Options), menuOptionsMax)
	}
	options := r.options(s.Options, "plain_text", "plain_text")
	el := Block{"type": "static_select", "action_id": s.ID}
	setStaticOptions(el, options)
	r.setPlaceholder(el, s.Placeholder)
	if o := findOption(options, s.InitialOption); o != nil {
		el["initial_option"] = o
	}
	return el, nil
}

func (r *blockRenderer) multiSelect(s card.MultiSelect) (Block, error) {
	if len(s.Options) > menuOptionsMax {
		return nil, tooManyOptions("multi_static_select", s.ID, len(s.Options), menuOptionsMax)
	}
	options := r.options(s.Options, "plain_text", "plain_text")
	el := Block{"type": "multi_static_select", "action_id": s.ID, "options": options}
	setInitialOptions(el, options, s.InitialOptions)
	r.setPlaceholder(el, s.Placeholder)
	if s.MaxSelectedItems > 0 {
		el["max_selected_items"] = s.MaxSelectedItems
	}
	return el, nil
}

func (r *blockRenderer) checkboxes(c card.Checkboxes) (Block, error) {
	if len(c.Options) > checkboxOptionsMax {
		return nil, tooManyOptions("checkboxes", c.ID, len(c.Options), checkboxOptionsMax)
	}
	options := r.options(c.Options, "mrkdwn", "plain_text")
	el := Block{"type": "checkboxes", "action_id": c.ID, "options": options}
	setInitialOptions(el, options, c.InitialOptions)
	return el, nil
}

func (r *blockRenderer) radioButtons(s card.RadioSelect, descriptionType string) Block {
	options := r.options(s.Options[:min(len(s.Options), radioOptionsMax)], "mrkdwn", descriptionType)
	el := Block{"type": "radio_buttons", "action_id": s.ID, "options": options}
	if o := findOption(options, s.InitialOption); o != nil {
		el["initial_option"] = o
	}
	return el
}

func (r *blockRenderer) options(opts []card.Option, labelType, descriptionType string) []Block {
	out := make([]Block, len(opts))
	for i, o := range opts {
		out[i] = r.option(o, labelType, descriptionType)
	}
	return out
}

// option renders an option of a menu, radio buttons or checkboxes. Each text
// is a "plain_text" or "mrkdwn" object; menus take only plain text.
func (r *blockRenderer) option(o card.Option, labelType, descriptionType string) Block {
	text := func(kind, s string) map[string]any {
		if kind == "mrkdwn" {
			return mrkdwnText(truncateMrkdwn(r.convertEmoji(s), optionTextMax))
		}
		return plainText(truncate(r.convertEmoji(s), optionTextMax), false)
	}
	opt := Block{"text": text(labelType, o.Label), "value": o.Value}
	if o.Description != "" {
		opt["description"] = text(descriptionType, o.Description)
	}
	return opt
}

func tooManyOptions(kind, id string, n, limit int) error {
	return fmt.Errorf("slack: a %s takes at most %d options, %q has %d", kind, limit, id, n)
}

// fields renders fields as sections, as many as Slack's limit on fields
// needs.
func (r *blockRenderer) fields(f card.Fields) []Block {
	const budget = fieldTextMax - len("\n")
	fields := make([]any, len(f))
	for i, field := range f {
		rawLabel := stripMarkdownBold(linksToMrkdwn(r.convertEmoji(field.Label)))
		rawValue := markdownToMrkdwn(r.convertEmoji(field.Value))
		reserve := min(textLen(rawValue), budget/2)
		label := boldMrkdwn(rawLabel, budget-reserve)
		value := truncateMrkdwn(rawValue, budget-textLen(label))
		fields[i] = mrkdwnText(label + "\n" + value)
	}
	var blocks []Block
	for part := range slices.Chunk(fields, sectionFieldsMax) {
		blocks = append(blocks, Block{"type": "section", "fields": part})
	}
	return blocks
}

// table renders a data_table block (paginated and sortable), a table block
// for a header-only table, or text in a code block for a table beyond
// Slack's limits or after the message's first table. A table without cells
// renders as nothing.
func (r *blockRenderer) table(t card.Table) []Block {
	columns := len(t.Headers)
	for _, row := range t.Rows {
		columns = max(columns, len(row))
	}
	if columns == 0 {
		return nil
	}
	// Slack wants as many cells in every row, and text in each of them.
	chars := 0
	cells := func(texts []string) []Block {
		row := make([]Block, columns)
		for i := range row {
			text := ""
			if i < len(texts) {
				text = r.convertEmoji(texts[i])
			}
			text = cmp.Or(text, " ")
			chars += textLen(text)
			row[i] = Block{"type": "raw_text", "text": text}
		}
		return row
	}
	header := cells(t.Headers)
	rows := [][]Block{header}
	for _, row := range t.Rows {
		rows = append(rows, cells(row))
	}
	if r.usedTable || len(t.Rows) > tableRowsMax || columns > tableColumnsMax || chars > tableCharsMax {
		return []Block{asciiBlock(r.convertEmoji(markdown.GridASCII(t.Headers, t.Rows)))}
	}
	r.usedTable = true
	if len(t.Rows) == 0 {
		// A data table needs a header row and at least one data row.
		return []Block{{"type": "table", "rows": [][]Block{header}}}
	}
	caption := t.Caption
	if caption == "" {
		caption = "Table"
	}
	b := Block{"type": "data_table", "caption": r.convertEmoji(caption), "rows": rows}
	if t.PageSize != 0 {
		b["page_size"] = max(1, min(tablePageSizeMax, t.PageSize))
	}
	return []Block{b}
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
	return asciiBlock(r.convertEmoji(card.ChartFallbackText(c)))
}

func (r *blockRenderer) dataVisualization(c card.Chart) Block {
	title := r.convertEmoji(c.Title)
	if n := textLen(title); n == 0 || n > chartTitleMax {
		return nil
	}
	var chart Block
	if c.Kind == card.Pie {
		chart = pieChart(c)
	} else {
		chart = seriesChart(c)
	}
	if chart == nil {
		return nil
	}
	return Block{"type": "data_visualization", "title": title, "chart": chart}
}

// pieChart returns c as a Slack pie chart, or nil when Slack would refuse it.
func pieChart(c card.Chart) Block {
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
	return Block{"type": "pie", "segments": segments}
}

// seriesChart returns c as a Slack chart with axes, or nil when Slack would
// refuse it.
func seriesChart(c card.Chart) Block {
	if len(c.Categories) == 0 || len(c.Categories) > chartDataPointsMax || hasDuplicates(c.Categories) ||
		len(c.Series) == 0 || len(c.Series) > chartSeriesMax ||
		textLen(c.XLabel) > chartTitleMax || textLen(c.YLabel) > chartTitleMax {
		return nil
	}
	names := make([]string, len(c.Series))
	series := make([]Block, len(c.Series))
	for i, s := range c.Series {
		names[i] = s.Name
		data := seriesData(s, c.Categories)
		if data == nil {
			return nil
		}
		series[i] = Block{"name": s.Name, "data": data}
	}
	if hasDuplicates(names) || !validChartLabels(names) || !validChartLabels(c.Categories) {
		return nil
	}
	axis := Block{"categories": c.Categories}
	if c.XLabel != "" {
		axis["x_label"] = c.XLabel
	}
	if c.YLabel != "" {
		axis["y_label"] = c.YLabel
	}
	return Block{"type": string(c.Kind), "series": series, "axis_config": axis}
}

// seriesData returns the points of s in the order of categories, or nil when
// it does not have one for each.
func seriesData(s card.Series, categories []string) []Block {
	if len(s.Data) != len(categories) {
		return nil
	}
	values := make(map[string]float64, len(s.Data))
	for _, p := range s.Data {
		values[p.Label] = p.Value
	}
	data := make([]Block, len(categories))
	for i, category := range categories {
		v, ok := values[category]
		if !ok {
			return nil
		}
		data[i] = Block{"label": category, "value": v}
	}
	return data
}

func validChartLabels(labels []string) bool {
	return !slices.ContainsFunc(labels, func(l string) bool { return !validChartLabel(l) })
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
	content = Escape(content)
	if textLen(content) > sectionTextMax-fences {
		content = keepMrkdwnPrefix(content, sectionTextMax-fences) + ellipsis
	}
	return section("```\n" + content + "\n```")
}

// setStaticOptions sets a menu's options, with a search box on lists
// longer than Slack's ten-option radio groups.
func setStaticOptions(el Block, options []Block) {
	el["options"] = options
	if len(options) > radioOptionsMax {
		el["show_search_input"] = true
	}
}

// setInitialOptions selects the options whose values are in initial.
func setInitialOptions(el Block, options []Block, initial []string) {
	var selected []Block
	for _, o := range options {
		if slices.Contains(initial, o["value"].(string)) {
			selected = append(selected, o)
		}
	}
	if len(selected) > 0 {
		el["initial_options"] = selected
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

// markdownToMrkdwn turns the **bold** and the links of Markdown into mrkdwn. The
// rest of a card's text may be mrkdwn already.
func markdownToMrkdwn(s string) string {
	return markdownBoldPattern.ReplaceAllString(linksToMrkdwn(s), "*$1*")
}

// markdownLinkPattern matches a Markdown link or image. Its first alternatives
// match code, in which there are none, and escapes, as \[ starts none. The label
// may hold brackets, as that of a numbered source, [[1]](https://…), does, and a
// title may follow the address.
var markdownLinkPattern = regexp.MustCompile("(?s)```.*?```|``(?:(?:`|`{3,})?[^`\n])+``|`[^`\n]*`|" +
	`\\[\\!\[]|!?\[((?:\\.|[^\[\]\\\n]|\[[^\[\]\n]*\])+)\]\(((?:https?://|mailto:)(?:[^\s()<>]|\([^\s()<>]*\))+)(?:[ \t]+(?:"[^"\n]*"|'[^'\n]*'))?\)`)

// linksToMrkdwn turns Markdown links into Slack's.
func linksToMrkdwn(s string) string {
	return markdownLinkPattern.ReplaceAllStringFunc(s, func(m string) string {
		if g := markdownLinkPattern.FindStringSubmatch(m); g[2] != "" {
			return mrkdwnLink(g[2], linksToLabels(g[1]))
		}
		return m
	})
}

// linksToLabels replaces Markdown links and images with their labels, for a text
// that is a link's label itself, such as the image of a badge.
func linksToLabels(s string) string {
	return markdownLinkPattern.ReplaceAllStringFunc(s, func(m string) string {
		if g := markdownLinkPattern.FindStringSubmatch(m); g[2] != "" {
			return g[1]
		}
		return m
	})
}

// boldMrkdwn returns text in bold, cut to at most maxLen characters. mrkdwn
// has no bold that starts or ends with a blank or reaches over a line break,
// so each line is bold by itself, inside of its blanks.
func boldMrkdwn(text string, maxLen int) string {
	bolder := func(text string) string {
		lines := strings.Split(text, "\n")
		for i, line := range lines {
			if bare := strings.TrimSpace(line); bare != "" {
				lines[i] = strings.Replace(line, bare, "*"+bare+"*", 1)
			}
		}
		return strings.Join(lines, "\n")
	}
	// The markers depend on which lines are left.
	for budget := maxLen; ; {
		out := bolder(truncateMrkdwn(text, budget))
		over := textLen(out) - maxLen
		if over <= 0 {
			return out
		}
		budget -= (over + 2) / 3 // a character takes at most two markers along
	}
}

// stripMarkdownBold removes the ** of Markdown bold, for text that is bold
// already.
func stripMarkdownBold(s string) string {
	return markdownBoldPattern.ReplaceAllString(s, "$1")
}

// Slack's limits: lengths in characters, and counts.
const (
	headerTextMax       = 150
	buttonTextMax       = 75
	sectionTextMax      = 3000
	fieldTextMax        = 2000
	textObjectMax       = 3000
	imageAltMax         = 2000
	optionTextMax       = 75
	placeholderMax      = 150
	inputLabelMax       = 2000
	sectionFieldsMax    = 10
	actionElementsMax   = 25
	radioOptionsMax     = 10
	checkboxOptionsMax  = 10
	menuOptionsMax      = 100
	visibleToMax        = 10  // undocumented; blocks.validate enforces it
	tableRowsMax        = 200 // below the header
	tableColumnsMax     = 20
	tableCharsMax       = 20_000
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
