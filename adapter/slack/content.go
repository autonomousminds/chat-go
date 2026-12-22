package slack

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/autonomousminds/chat-go/markdown"
)

// A part is a piece of what a message shows. Only one of its fields is set,
// but for rich text, which has mrkdwn, its links and, for when it is too long to
// parse, literal.
type part struct {
	// mrkdwn is text with markup.
	mrkdwn string
	// literal is text in which only Slack's <…> tokens and escapes mean
	// anything; other punctuation stays as written.
	literal string
	table   *slackTable
	// links are the addresses that rich text links to.
	links []string
	// quoted is set for the content of a message that this one forwards.
	quoted bool
}

// slackTable is the content of a table block.
type slackTable struct {
	rows [][]tableCell
	// headerless is set when no row is marked as the header.
	headerless bool
}

// tableCell is what a cell of a table shows. Both fields are as in part:
// literal is always there, and mrkdwn too for a cell with formatted text.
type tableCell struct {
	literal, mrkdwn string
}

// messageContent renders what a message shows: its blocks or its text, then
// its attachments, and then the messages it forwards, as quotes. name labels
// the mentions in a string with names; see Adapter.mentionNamer.
func messageContent(ev *event, name func(string) string) *markdown.Root {
	named := func(parts []part) (size int) {
		for i := range parts {
			parts[i] = parts[i].mapText(name)
			size += parts[i].mrkdwnLen()
		}
		return size
	}
	parts := append(authorParts(ev, bodyParts(ev)), sharedParts(ev)...)
	size := named(parts)
	if size > maxParseLength {
		// The message's own text is shorter, as rich text escapes all
		// punctuation, and can do without a Markdown parser.
		parts = append(authorParts(ev, textParts(ev, ev.Text)), sharedParts(ev)...)
		size = named(parts)
	}
	plain := size > maxParseLength // the limit is for the whole message
	root := markdown.Doc()
	for _, p := range parts {
		nodes := p.nodes(plain)
		if p.quoted && len(nodes) > 0 {
			nodes = []markdown.Node{markdown.Quote(nodes...)}
		}
		root.Children = append(root.Children, nodes...)
	}
	return root
}

// authorParts returns what a message's author wrote: all it shows but the
// previews of its links. body is its content without attachments.
func authorParts(ev *event, body []part) []part {
	parts := body
	for _, att := range authorAttachments(ev) {
		parts = append(parts, attachmentParts(att)...)
	}
	return parts
}

// sharedParts returns the messages that this one forwards, each after the name
// of who wrote it. They are not the author's words, so they do not mention the
// bot, and as Slack may add them to a message later, they do not edit it.
func sharedParts(ev *event) []part {
	var parts []part
	for _, att := range ev.Attachments {
		if !isShare(att) {
			continue
		}
		shared := sharedMessage(att)
		if author := strings.TrimSpace(str(att["author_name"])); author != "" && shared != nil {
			shared = slices.Insert(shared, 0, part{literal: Escape(author) + ":"})
		}
		for i := range shared {
			shared[i].quoted = true
		}
		parts = append(parts, shared...)
	}
	return parts
}

// sharedMessage returns the content of the message that an attachment forwards.
func sharedMessage(att Block) []part {
	text := str(att["text"])
	var parts []part
	readable := true
	for _, m := range list(att["message_blocks"]) {
		m, _ := m.(Block)
		message, _ := m["message"].(Block)
		shown, ok := blockListParts(list(message["blocks"]), text)
		parts = append(parts, shown...)
		readable = readable && ok
	}
	if (parts == nil || !readable) && strings.TrimSpace(text) != "" {
		return []part{{mrkdwn: text}}
	}
	return parts
}

// isShare reports whether an attachment is a message that the author forwarded.
func isShare(att Block) bool { return att["is_share"] == true }

// bodyParts returns a message's content without its attachments. Slack
// shows the blocks of a message that has them, and its text only in
// notifications. A message typed in Slack has rich_text blocks and its text
// leaves out tables and does not tell what is markup: "__init__" and "# 1"
// are there as they are here.
func bodyParts(ev *event) []part {
	if body, ok := richTextBody(ev); ok {
		return textParts(ev, body)
	}
	return textParts(ev, ev.Text)
}

// textParts returns what bodyParts does, with mrkdwn for the rich text in the
// message.
func textParts(ev *event, mrkdwn string) []part {
	if parts := layoutParts(ev); parts != nil {
		return parts
	}
	var parts []part
	text := part{mrkdwn: mrkdwn}
	// Where a table stood in the text is not known, only whether it came
	// before all of it.
	placed := false
	for _, b := range ev.Blocks {
		if t := parseTable(b); t != nil {
			parts = append(parts, part{table: t})
		} else if !isTable(b) && !isWordless(b) && !placed {
			parts, placed = append(parts, text), true
		}
	}
	if !placed {
		parts = append(parts, text)
	}
	return parts
}

// layoutParts returns the content of a message laid out with blocks, as apps
// post, in the order of the blocks. It returns nil when the blocks hold no
// text or something this package cannot read; the message's text then has
// to do. So it does for rich text without other blocks around it, which
// richTextBody reads.
func layoutParts(ev *event) []part {
	var parts []part
	hasText, hasLayout := false, false
	for _, b := range ev.Blocks {
		if isWordless(b) {
			continue
		}
		shown, ok := blockParts(b, ev.Text)
		if !ok {
			return nil
		}
		hasLayout = hasLayout || b["type"] != "rich_text" && !isTable(b)
		hasText = hasText || len(shown) > 0 && !isTable(b)
		parts = append(parts, shown...)
	}
	if !hasText || !hasLayout {
		return nil
	}
	return parts
}

// blockListParts returns the content of the blocks that this package can read,
// and whether those are all of them. text is as for blockParts.
func blockListParts(blocks []any, text string) (parts []part, ok bool) {
	ok = true
	for _, b := range blocks {
		b, _ := b.(Block)
		shown, readable := blockParts(b, text)
		parts = append(parts, shown...)
		ok = ok && readable
	}
	return parts, ok
}

// blockParts returns the content of one block, and whether this package can
// read blocks of its kind. text is the message's, which may label mentions.
func blockParts(b Block, text string) (parts []part, ok bool) {
	add := func(objects ...any) {
		for _, o := range objects {
			o, _ := o.(Block)
			text := strings.TrimSpace(str(o["text"]))
			switch {
			case text == "":
			case o["type"] == "mrkdwn":
				parts = append(parts, part{mrkdwn: text})
			case o["type"] == "plain_text":
				parts = append(parts, part{literal: Escape(text)})
			}
		}
	}
	switch b["type"] {
	case "rich_text":
		elements := list(b["elements"])
		if slices.ContainsFunc(elements, isUnknownElement) {
			return nil, false
		}
		if body := richTextBlock(elements); strings.TrimSpace(body) != "" {
			parts = append(parts, part{mrkdwn: labelTokens(body, text), literal: elementText(b), links: linkElements(b)})
		}
	case "section":
		add(b["text"])
		add(list(b["fields"])...)
	case "header":
		add(b["text"])
	case "context":
		add(list(b["elements"])...)
	case "image":
		add(b["title"])
	case "table", "data_table":
		if t := parseTable(b); t != nil {
			parts = append(parts, part{table: t})
		}
	default:
		return nil, isWordless(b)
	}
	return parts, true
}

// isWordless reports whether a block has nothing to read in it.
func isWordless(b Block) bool {
	switch b["type"] {
	case "divider", "actions", "context_actions":
		return true
	}
	return false
}

// authorAttachments returns a message's attachments that its author wrote.
func authorAttachments(ev *event) []Block {
	var own []Block
	for _, att := range ev.Attachments {
		if !isPreview(att) {
			own = append(own, att)
		}
	}
	return own
}

// isPreview reports whether an attachment is not the author's own: Slack or
// another app added it to preview a link in the message, or it is a message
// that the author forwarded.
func isPreview(att Block) bool {
	return isShare(att) || att["is_msg_unfurl"] == true || att["is_app_unfurl"] == true || unfurledURL(att) != ""
}

// unfurledURL returns the link an attachment previews, or "".
func unfurledURL(att Block) string {
	return cmp.Or(str(att["from_url"]), str(att["original_url"]))
}

// attachmentParts returns the content of an attachment, the older way for
// an app to lay out a message. It shows its blocks, if it has any, or else its
// texts, which are plain unless mrkdwn_in lists them.
func attachmentParts(att Block) []part {
	// Slack sends no text for blocks that this package cannot read.
	if parts, _ := blockListParts(list(att["blocks"]), ""); parts != nil {
		return parts
	}
	mrkdwnIn := map[any]bool{}
	for _, field := range list(att["mrkdwn_in"]) {
		mrkdwnIn[field] = true
	}
	var parts []part
	add := func(text string, mrkdwn bool) {
		text = strings.TrimSpace(text)
		last := len(parts) - 1
		switch {
		case text == "":
		case mrkdwn:
			parts = append(parts, part{mrkdwn: text})
		case last >= 0 && parts[last].literal != "":
			parts[last].literal += "\n" + text
		default:
			parts = append(parts, part{literal: text})
		}
	}
	title := strings.TrimSpace(str(att["title"]))
	if link := str(att["title_link"]); link != "" {
		if title != "" {
			title = "|" + Escape(title)
		}
		title = "<" + Escape(link) + title + ">"
	}
	add(str(att["pretext"]), mrkdwnIn["pretext"])
	add(title, false)
	add(str(att["text"]), mrkdwnIn["text"])
	for _, f := range list(att["fields"]) {
		f, _ := f.(Block)
		title, value := strings.TrimSpace(str(f["title"])), strings.TrimSpace(str(f["value"]))
		if title != "" && value != "" {
			title += ": "
		}
		add(title+value, mrkdwnIn["fields"])
	}
	if fallback := str(att["fallback"]); parts == nil && fallback != noPreview {
		add(fallback, false)
	}
	return parts
}

// noPreview is the fallback that Slack gives an attachment with blocks.
const noPreview = "[no preview available]"

// mapText returns p with f applied to each of its strings.
func (p part) mapText(f func(string) string) part {
	if p.table == nil {
		p.mrkdwn, p.literal = f(p.mrkdwn), f(p.literal)
		return p
	}
	t := &slackTable{headerless: p.table.headerless, rows: make([][]tableCell, len(p.table.rows))}
	for i, row := range p.table.rows {
		t.rows[i] = make([]tableCell, len(row))
		for j, cell := range row {
			t.rows[i][j] = tableCell{literal: f(cell.literal), mrkdwn: f(cell.mrkdwn)}
		}
	}
	p.table = t
	return p
}

// mrkdwnLen is the length of the mrkdwn in p.
func (p part) mrkdwnLen() int {
	n := len(p.mrkdwn)
	if p.table != nil {
		for _, row := range p.table.rows {
			for _, cell := range row {
				n += len(cell.mrkdwn)
			}
		}
	}
	return n
}

// nodes renders p. If plain is set, only links are read as markup.
func (p part) nodes(plain bool) []markdown.Node {
	switch {
	case p.table != nil:
		return []markdown.Node{p.table.node(plain)}
	case strings.TrimSpace(p.mrkdwn) == "", plain && p.literal != "":
	case plain:
		root, _ := mrkdwnFallback(p.mrkdwn)
		return root.Children
	default:
		return ParseMrkdwn(p.mrkdwn).Children
	}
	return literalParagraphs(p.literal)
}

func (t *slackTable) node(plain bool) *markdown.Table {
	table := &markdown.Table{}
	if t.headerless {
		// The first row of a Markdown table is its header.
		width := 0
		for _, row := range t.rows {
			width = max(width, len(row))
		}
		table.Children = append(table.Children, tableRow(make([]tableCell, width), plain))
	}
	for _, row := range t.rows {
		table.Children = append(table.Children, tableRow(row, plain))
	}
	return table
}

func tableRow(cells []tableCell, plain bool) *markdown.TableRow {
	row := &markdown.TableRow{}
	for _, c := range cells {
		cell := &markdown.TableCell{}
		if c.literal != "" {
			content, _ := mrkdwnFallback(c.literal)
			if c.mrkdwn != "" && !plain {
				content = ParseMrkdwn(c.mrkdwn)
			}
			// A cell holds inline content only.
			for i, n := range content.Children {
				if i > 0 {
					cell.Children = append(cell.Children, markdown.T("\n"))
				}
				if p, ok := n.(*markdown.Paragraph); ok {
					cell.Children = append(cell.Children, p.Children...)
				} else {
					cell.Children = append(cell.Children, markdown.T(markdown.PlainText(n)))
				}
			}
		}
		row.Children = append(row.Children, cell)
	}
	return row
}

// literalParagraphs renders plain text: a blank line separates paragraphs,
// and a line break stays one.
func literalParagraphs(text string) []markdown.Node {
	var paragraphs, line []markdown.Node
	flush := func() {
		if line != nil {
			paragraphs = append(paragraphs, markdown.P(line...))
			line = nil
		}
	}
	for s := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(s) == "" {
			flush()
			continue
		}
		if line != nil {
			line = append(line, &markdown.Break{})
		}
		root, _ := mrkdwnFallback(s)
		line = append(line, markdown.Children(root.Children[0])...)
	}
	flush()
	return paragraphs
}

func isTable(b Block) bool { return b["type"] == "table" || b["type"] == "data_table" }

// parseTable reads a table block, or returns nil if b is none or is empty.
func parseTable(b Block) *slackTable {
	if !isTable(b) {
		return nil
	}
	t := &slackTable{}
	for _, row := range list(b["rows"]) {
		row := list(row)
		if len(row) == 0 {
			continue
		}
		if len(t.rows) == 0 {
			// A data_table starts with its header. In a table, a header
			// is bold.
			t.headerless = b["type"] == "table" && !hasBold(row)
		}
		cells := make([]tableCell, len(row))
		for i, v := range row {
			cells[i].literal = strings.TrimSpace(elementText(v))
			cell, _ := v.(Block)
			elements := list(cell["elements"])
			if cell["type"] == "rich_text" && !slices.ContainsFunc(elements, isUnknownElement) {
				cells[i].mrkdwn = richTextBlock(elements)
			}
		}
		t.rows = append(t.rows, cells)
	}
	if t.rows == nil {
		return nil
	}
	return t
}

func hasBold(elements []any) bool {
	for _, e := range elements {
		e, _ := e.(Block)
		if styled(e, "bold") || hasBold(list(e["elements"])) {
			return true
		}
	}
	return false
}

// elementText returns what a table cell or a rich text element says, without
// its styles, as the literal text of a part.
func elementText(v any) string {
	e, _ := v.(Block)
	text := str(e["text"])
	switch e["type"] {
	case nil:
		return ""
	case "link":
		url := str(e["url"])
		switch {
		case url == "":
			return Escape(text)
		case text == "":
			return "<" + url + ">"
		}
		return "<" + url + "|" + Escape(text) + ">"
	case "emoji":
		return wrapped(":", str(e["name"]), ":")
	case "user":
		return wrapped("<@", str(e["user_id"]), ">")
	case "broadcast":
		return wrapped("@", str(e["range"]), "")
	case "channel":
		return wrapped("<#", str(e["channel_id"]), ">")
	case "usergroup":
		return wrapped("<!subteam^", str(e["usergroup_id"]), ">")
	case "date":
		if fallback := str(e["fallback"]); fallback != "" {
			return Escape(fallback)
		}
		if ts, ok := e["timestamp"].(float64); ok {
			return time.Unix(int64(ts), 0).UTC().Format(time.DateOnly)
		}
		return ""
	case "color":
		return Escape(str(e["value"]))
	case "team":
		return Escape(str(e["team_id"]))
	}
	if text := cmp.Or(text, str(e["label"]), str(e["url"]), str(e["file_id"]), scalar(e["value"])); text != "" {
		return Escape(text)
	}
	children := list(e["elements"])
	texts := make([]string, len(children))
	for i, child := range children {
		texts[i] = elementText(child)
	}
	separator := ""
	if e["type"] == "rich_text" || e["type"] == "rich_text_list" {
		separator = "\n"
	}
	return strings.Join(texts, separator)
}

// styled reports whether a rich text element has a style, such as "bold".
func styled(e Block, style string) bool {
	styles, _ := e["style"].(Block)
	return styles[style] == true
}

// scalar returns a JSON string, number or boolean as text, and "" for
// anything else.
func scalar(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case float64, bool:
		b, _ := json.Marshal(v) // both always encode
		return string(b)
	}
	return ""
}

func wrapped(before, s, after string) string {
	if s == "" {
		return ""
	}
	return before + s + after
}

// str returns v if it is a string, and list if it is a list; anything else
// gives the zero value.
func str(v any) string {
	s, _ := v.(string)
	return s
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}
