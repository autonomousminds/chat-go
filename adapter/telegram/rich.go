package telegram

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// RichMessageLimit is the most characters (Unicode code points) of a rich
// message's Markdown.
const RichMessageLimit = 32768

// fitsRich reports whether md fits in one rich message.
func fitsRich(md string) bool {
	return len(md) <= RichMessageLimit || utf8.RuneCountInString(md) <= RichMessageLimit
}

// truncateRich cuts md to the rich message limit, closing any formatting
// the cut leaves open and ending it with "...".
func truncateRich(md string) string {
	if fitsRich(md) {
		return md
	}
	runes := []rune(md)
	end := RichMessageLimit - 3
	for end > 0 {
		var r markdown.StreamRenderer
		r.Push(string(runes[:end]))
		out := r.Finish() + "..."
		n := utf8.RuneCountInString(out)
		if n <= RichMessageLimit {
			return out
		}
		end -= n - RichMessageLimit
	}
	return "..."
}

// RichToMarkdown renders an incoming rich message as Markdown.
func RichToMarkdown(m *RichMessage) string {
	return joinBlocks(m.Blocks, richBlock, "\n\n")
}

// RichToText renders an incoming rich message as plain text.
func RichToText(m *RichMessage) string {
	return joinBlocks(m.Blocks, plainBlock, "\n\n")
}

// joinBlocks renders blocks, drops the empty ones and joins the rest.
func joinBlocks(blocks []RichBlock, render func(RichBlock) string, sep string) string {
	var parts []string
	for _, b := range blocks {
		if s := render(b); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.TrimSpace(strings.Join(parts, sep))
}

var (
	markdownPunctuation = regexp.MustCompile("[!-/:-@\\[-`{-~]")
	backtickRuns        = regexp.MustCompile("`+")
	orderedLabel        = regexp.MustCompile(`^\d{1,9}[.)]$`)
)

// richText renders t as inline Markdown.
func richText(t *RichText) string {
	return richInline(&RichText{Parts: nestRich(richLeaves(t, nil), richFormats)}, 0, 0)
}

// richFormats are the types of rich text that format their content, in the
// order that nestRich nests them. A link can be of three types, which exclude
// each other.
var richFormats = [][]string{
	{"url", "email_address", "phone_number"},
	{"underline"}, {"spoiler"}, {"marked"}, {"subscript"}, {"superscript"},
	{"bold"}, {"italic"}, {"strikethrough"},
}

// richLeaf is a piece of rich text with the formats around it, at most one of
// each kind.
type richLeaf struct {
	text    RichText
	formats []*RichText
}

// format returns the leaf's format of one of types, or nil.
func (l richLeaf) format(types []string) *RichText {
	i := slices.IndexFunc(l.formats, func(f *RichText) bool { return slices.Contains(types, f.Type) })
	if i < 0 {
		return nil
	}
	return l.formats[i]
}

// richLeaves returns the pieces of t, which formats are around.
func richLeaves(t *RichText, formats []*RichText) []richLeaf {
	switch {
	case t == nil:
		return nil
	case t.Type == "" && (t.IsArray || t.Parts != nil):
		var leaves []richLeaf
		for i := range t.Parts {
			leaves = append(leaves, richLeaves(&t.Parts[i], formats)...)
		}
		return leaves
	case t.Type == "code":
		return []richLeaf{{RichText{Type: "code", Text: &RichText{Plain: plainText(t.Text)}}, formats}}
	case t.Text == nil:
		return []richLeaf{{*t, formats}}
	}
	for _, types := range richFormats {
		if slices.Contains(types, t.Type) && (richLeaf{formats: formats}).format(types) == nil {
			formats = append(slices.Clip(formats), t)
			break
		}
	}
	// Mentions, hashtags, dates and the like show their text.
	return richLeaves(t.Text, formats)
}

// nestRich puts the leaves back in their formats. Neighbours that share a
// format get it once: two pairs of marks that touch would read as other marks.
func nestRich(leaves []richLeaf, kinds [][]string) []RichText {
	var out []RichText
	if len(kinds) == 0 {
		for _, l := range leaves {
			if n := len(out); n > 0 && l.text.Type == "code" && out[n-1].Type == "code" {
				out[n-1].Text = &RichText{Plain: out[n-1].Text.Plain + l.text.Text.Plain}
				continue
			}
			out = append(out, l.text)
		}
		return out
	}
	for len(leaves) > 0 {
		f := leaves[0].format(kinds[0])
		n := 1
		for n < len(leaves) && sameFormat(leaves[n].format(kinds[0]), f) {
			n++
		}
		inner := nestRich(leaves[:n], kinds[1:])
		if f != nil {
			formatted := *f
			formatted.Text = &RichText{Parts: inner}
			inner = []RichText{formatted}
		}
		out = append(out, inner...)
		leaves = leaves[n:]
	}
	return out
}

// sameFormat reports whether neighbours with formats a and b are formatted as
// one. Links stay as they were.
func sameFormat(a, b *RichText) bool {
	return a == b || a != nil && b != nil && a.Type == b.Type && !slices.Contains(richFormats[0], a.Type)
}

// richInline renders t as inline Markdown that stands between the characters
// before and after, or 0 for none.
func richInline(t *RichText, before, after rune) string {
	if t == nil {
		return ""
	}
	if t.Type == "" {
		if t.IsArray || t.Parts != nil {
			var b strings.Builder
			for i := range t.Parts {
				if b.Len() > 0 {
					before, _ = utf8.DecodeLastRuneInString(b.String())
				}
				part := richInline(&t.Parts[i], before, firstOf(t.Parts[i+1:], after))
				if marksTouch(b.String(), part) {
					part = escapeRich(plainText(&t.Parts[i]))
				}
				b.WriteString(part)
			}
			return b.String()
		}
		return escapeRich(t.Plain)
	}
	inner := func() string { return richInline(t.Text, 0, 0) }
	switch t.Type {
	case "bold":
		return richEmphasis("**", t.Text, before, after)
	case "italic":
		if isWordRune(before) || isWordRune(after) {
			return richEmphasis("*", t.Text, before, after) // "_" marks nothing inside a word
		}
		return richEmphasis("_", t.Text, before, after)
	case "underline":
		return "<u>" + inner() + "</u>"
	case "strikethrough":
		return richEmphasis("~~", t.Text, before, after)
	case "spoiler":
		return "||" + inner() + "||"
	case "subscript":
		return "<sub>" + inner() + "</sub>"
	case "superscript":
		return "<sup>" + inner() + "</sup>"
	case "marked":
		return "==" + inner() + "=="
	case "code":
		return inlineCode(plainText(t.Text))
	case "custom_emoji":
		return t.Value
	case "mathematical_expression":
		return "$" + t.Value + "$"
	case "url":
		return "[" + inner() + "](" + linkDestination(t.URL) + ")"
	case "email_address":
		return "[" + inner() + "](" + linkDestination("mailto:"+t.Value) + ")"
	case "phone_number":
		return "[" + inner() + "](" + linkDestination("tel:"+t.Value) + ")"
	case "anchor":
		return ""
	}
	// date_time, text_mention, mention, hashtag, cashtag, bot_command,
	// bank_card_number, anchor_link, reference and reference_link show
	// their text.
	return richInline(t.Text, before, after)
}

func escapeRich(s string) string { return markdownPunctuation.ReplaceAllString(s, `\$0`) }

// marksTouch reports whether the marks that end a and start b are of one kind,
// which would read as one longer mark.
func marksTouch(a, b string) bool {
	return a != "" && b != "" && a[len(a)-1] == b[0] && strings.IndexByte("*_~`", b[0]) >= 0 &&
		!endsWithOrphanBackslash(a[:len(a)-1])
}

// richEmphasis renders t between marks. White space at its edges, and
// punctuation there that touches a word outside, go outside the marks, which
// would not count next to them. Where markup is in the way, t gets no marks.
func richEmphasis(marks string, t *RichText, before, after rune) string {
	inner := richInline(t, 0, 0)
	lead, trail := "", ""
	for prev := before; inner != ""; {
		r, size := utf8.DecodeRuneInString(inner)
		escaped := r == '\\'
		if escaped {
			r, size = utf8.DecodeRuneInString(inner[1:])
			size++
		}
		if canMark(r, prev) {
			break
		}
		if !escaped && !unicode.IsSpace(r) && r < utf8.RuneSelf {
			return richInline(t, before, after)
		}
		lead, inner, prev = lead+inner[:size], inner[size:], r
	}
	for next := after; inner != ""; {
		r, size := utf8.DecodeLastRuneInString(inner)
		escaped := endsWithOrphanBackslash(inner[:len(inner)-size])
		if escaped {
			size++
		}
		if canMark(r, next) {
			break
		}
		if !escaped && !unicode.IsSpace(r) && r < utf8.RuneSelf {
			return richInline(t, before, after)
		}
		trail, inner, next = inner[len(inner)-size:]+trail, inner[:len(inner)-size], r
	}
	if inner == "" {
		return lead + trail
	}
	if marksTouch(marks, inner) || marksTouch(inner, marks) {
		return richInline(t, before, after)
	}
	return lead + marks + inner + marks + trail
}

// firstOf returns the first character that parts show, or other.
func firstOf(parts []RichText, other rune) rune {
	for i := range parts {
		if s := plainText(&parts[i]); s != "" {
			return firstRune(s)
		}
	}
	return other
}

func plainText(t *RichText) string {
	if t == nil {
		return ""
	}
	switch t.Type {
	case "":
		if t.IsArray || t.Parts != nil {
			var b strings.Builder
			for i := range t.Parts {
				b.WriteString(plainText(&t.Parts[i]))
			}
			return b.String()
		}
		return t.Plain
	case "custom_emoji", "mathematical_expression":
		return t.Value
	case "anchor":
		return ""
	}
	return plainText(t.Text)
}

// inlineCode writes value as a code span, with a fence longer than any run
// of backticks inside it.
func inlineCode(value string) string {
	if value == "" {
		return ""
	}
	size := 1
	for _, run := range backtickRuns.FindAllString(value, -1) {
		size = max(size, len(run)+1)
	}
	marker := strings.Repeat("`", size)
	padding := ""
	boundarySpace := strings.HasPrefix(value, " ") && strings.HasSuffix(value, " ") && strings.TrimSpace(value) != ""
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") || boundarySpace {
		padding = " "
	}
	return marker + padding + value + padding + marker
}

func codeBlock(value, language string) string {
	marker := codeFence(value)
	info := strings.ReplaceAll(strings.NewReplacer("\r", " ", "\n", " ").Replace(language), "`", "")
	return marker + info + "\n" + value + "\n" + marker
}

// codeFence returns a code block's fence, longer than any run of backticks
// in value.
func codeFence(value string) string {
	size := 3
	for _, run := range backtickRuns.FindAllString(value, -1) {
		size = max(size, len(run)+1)
	}
	return strings.Repeat("`", size)
}

// linkDestination writes url as a <…> link destination.
func linkDestination(url string) string {
	return "<" + strings.NewReplacer(`\`, "%5C", "<", "%3C", ">", "%3E", "\r", "%0D", "\n", "%0A").Replace(url) + ">"
}

func richCaption(c *RichCaption, text func(*RichText) string) string {
	if c == nil {
		return ""
	}
	s := text(&c.Text)
	if c.Credit != nil {
		s += "\n" + text(c.Credit)
	}
	return s
}

// richMap renders the caption of a map, or the place it shows.
func richMap(b RichBlock, text func(*RichText) string) string {
	if s := richCaption(b.Caption, text); s != "" || b.Location == nil {
		return s
	}
	return describeLocation(b.Location)
}

// richItem renders a list item. The Markdown form keeps empty blocks, has a
// marker that Markdown knows, and indents what follows to stay in the item; the
// plain one leaves empty blocks out.
func richItem(item RichItem, render func(RichBlock) string, sep string, plain bool) string {
	label, indent := item.Label, "  "
	if !plain {
		if utf8.RuneCountInString(label) <= 1 {
			label = "-" // "•" and the like
		} else if orderedLabel.MatchString(label) {
			indent = strings.Repeat(" ", len(label)+1)
		}
	}
	checked := ""
	if item.HasCheckbox {
		checked = "[ ] "
		if item.IsChecked {
			checked = "[x] "
		}
	}
	var parts []string
	for _, b := range item.Blocks {
		s := render(b)
		if s == "" && plain {
			continue
		}
		parts = append(parts, s)
	}
	content := strings.ReplaceAll(strings.Join(parts, sep), "\n", "\n"+indent)
	return strings.TrimRight(label+" "+checked+content, " \t\n")
}

func quote(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
}

func richBlock(b RichBlock) string {
	switch b.Type {
	case "paragraph", "footer", "thinking":
		return richText(b.Text)
	case "heading":
		return strings.Repeat("#", min(6, max(1, b.Size))) + " " + richText(b.Text)
	case "pre":
		return codeBlock(plainText(b.Text), b.Language)
	case "divider":
		return "---"
	case "mathematical_expression":
		return "$$" + b.Expression + "$$"
	case "list":
		items := make([]string, len(b.Items))
		for i, item := range b.Items {
			items[i] = richItem(item, richBlock, "\n\n", false)
		}
		return strings.Join(items, "\n")
	case "blockquote", "expandable_blockquote":
		content := allBlocks(b.Blocks, richBlock, "\n\n")
		if len(b.Blocks) == 0 {
			content = richText(b.Text)
		}
		if b.Credit != nil {
			content += "\n\n" + richText(b.Credit)
		}
		return quote(content)
	case "pullquote":
		content := richText(b.Text)
		if b.Credit != nil {
			content += "\n\n" + richText(b.Credit)
		}
		return quote(content)
	case "collage", "slideshow":
		return joinNonEmpty("\n\n", joinBlocksRaw(b.Blocks, richBlock), richCaption(b.Caption, richText))
	case "table":
		return richTable(b)
	case "buttons":
		return richButtons(b.Buttons, richText)
	case "details":
		return richText(b.Summary) + "\n\n" + allBlocks(b.Blocks, richBlock, "\n\n")
	case "map":
		return richMap(b, richText)
	case "animation", "audio", "document", "photo", "video", "voice_note":
		return richCaption(b.Caption, richText)
	}
	return ""
}

func plainBlock(b RichBlock) string {
	switch b.Type {
	case "paragraph", "footer", "thinking", "heading", "pre":
		return plainText(b.Text)
	case "mathematical_expression":
		return b.Expression
	case "list":
		items := make([]string, len(b.Items))
		for i, item := range b.Items {
			items[i] = richItem(item, plainBlock, "\n", true)
		}
		return strings.Join(items, "\n")
	case "blockquote", "expandable_blockquote":
		content := joinBlocksRaw(b.Blocks, plainBlock)
		if len(b.Blocks) == 0 {
			content = plainText(b.Text)
		}
		if b.Credit != nil {
			content += "\n\n" + plainText(b.Credit)
		}
		return content
	case "pullquote":
		content := plainText(b.Text)
		if b.Credit != nil {
			content += "\n\n" + plainText(b.Credit)
		}
		return content
	case "collage", "slideshow":
		return joinNonEmpty("\n\n", joinBlocksRaw(b.Blocks, plainBlock), richCaption(b.Caption, plainText))
	case "table":
		rows := make([]string, len(b.Cells))
		for i, row := range b.Cells {
			cells := make([]string, len(row))
			for j, c := range row {
				cells[j] = plainText(c.Text)
			}
			rows[i] = strings.Join(cells, "\t")
		}
		content := strings.Join(rows, "\n")
		if b.TableCaption != nil {
			return plainText(b.TableCaption) + "\n\n" + content
		}
		return content
	case "buttons":
		return richButtons(b.Buttons, plainText)
	case "details":
		return plainText(b.Summary) + "\n\n" + joinBlocksRaw(b.Blocks, plainBlock)
	case "map":
		return richMap(b, plainText)
	case "animation", "audio", "document", "photo", "video", "voice_note":
		return richCaption(b.Caption, plainText)
	}
	return ""
}

// richButtons renders the labels of a row of buttons.
func richButtons(buttons []RichButton, text func(*RichText) string) string {
	labels := make([]string, len(buttons))
	for i := range buttons {
		labels[i] = text(&buttons[i].Text)
	}
	return joinNonEmpty(" / ", labels...)
}

// allBlocks renders and joins blocks, keeping empty ones.
func allBlocks(blocks []RichBlock, render func(RichBlock) string, sep string) string {
	parts := make([]string, len(blocks))
	for i, b := range blocks {
		parts[i] = render(b)
	}
	return strings.Join(parts, sep)
}

// joinBlocksRaw renders blocks and joins the non-empty ones with blank
// lines, without trimming.
func joinBlocksRaw(blocks []RichBlock, render func(RichBlock) string) string {
	var parts []string
	for _, b := range blocks {
		if s := render(b); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

func richTable(b RichBlock) string {
	caption := ""
	if b.TableCaption != nil {
		caption = richText(b.TableCaption)
	}
	if len(b.Cells) == 0 {
		return caption
	}
	columns := 0
	cells := make([][]string, len(b.Cells))
	for i, row := range b.Cells {
		for _, c := range row {
			cells[i] = append(cells[i], richCell(c.Text))
			for range min(c.Colspan, maxColspan) - 1 {
				cells[i] = append(cells[i], "")
			}
		}
		columns = max(columns, len(cells[i]))
	}
	rows := make([]string, len(cells))
	for i, row := range cells {
		// Markdown reads no table whose header is shorter than the rule
		// under it.
		row = append(row, make([]string, columns-len(row))...)
		rows[i] = "| " + strings.Join(row, " | ") + " |"
	}
	sep := make([]string, columns)
	for i := range sep {
		sep[i] = "---"
	}
	content := strings.Join(slices.Insert(rows, 1, "| "+strings.Join(sep, " | ")+" |"), "\n")
	if caption != "" {
		return caption + "\n\n" + content
	}
	return content
}

// maxColspan is the most columns of a table that one cell covers.
const maxColspan = 100

// richCell renders a table cell, which Markdown keeps on one line and ends at
// a "|", also one in code.
func richCell(t *RichText) string {
	s := strings.ReplaceAll(richText(t), "\n", " ")
	var b strings.Builder
	for i := range len(s) {
		if s[i] == '|' && !endsWithOrphanBackslash(s[:i]) {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// richMedia lists the files of a rich message as attachments, depth first.
func richMedia(blocks []RichBlock, out []richFile) []richFile {
	for _, b := range blocks {
		switch b.Type {
		case "list":
			for _, item := range b.Items {
				out = richMedia(item.Blocks, out)
			}
		case "blockquote", "expandable_blockquote", "collage", "slideshow", "details":
			out = richMedia(b.Blocks, out)
		case "animation":
			if m := b.Animation; m != nil {
				kind := chat.AttachmentVideo
				if strings.HasPrefix(m.MIMEType, "image/") {
					kind = chat.AttachmentImage
				}
				out = append(out, richFile{m.File, kind, m.FileName, m.MIMEType, m.Width, m.Height})
			}
		case "audio":
			if m := b.Audio; m != nil {
				out = append(out, richFile{m.File, chat.AttachmentAudio, m.FileName, m.MIMEType, 0, 0})
			}
		case "document":
			if m := b.Document; m != nil {
				out = append(out, richFile{m.File, chat.AttachmentFile, m.FileName, m.MIMEType, 0, 0})
			}
		case "photo":
			if n := len(b.Photo); n > 0 {
				p := b.Photo[n-1]
				out = append(out, richFile{p.File, chat.AttachmentImage, "", "image/jpeg", p.Width, p.Height})
			}
		case "video":
			if m := b.Video; m != nil {
				out = append(out, richFile{m.File, chat.AttachmentVideo, m.FileName, m.MIMEType, m.Width, m.Height})
			}
		case "voice_note":
			if m := b.VoiceNote; m != nil {
				out = append(out, richFile{m.File, chat.AttachmentAudio, "", m.MIMEType, 0, 0})
			}
		}
	}
	return out
}

// richFile is a file found in a rich message.
type richFile struct {
	file          File
	kind          chat.AttachmentType
	name          string
	mimeType      string
	width, height int
}

func joinNonEmpty(sep string, parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}
