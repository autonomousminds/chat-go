package telegram

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/autonomousminds/chat-go/internal/linktext"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	iutf16 "github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// Message limits, in UTF-16 code units.
const (
	// MessageLimit is the most characters of a text message.
	MessageLimit = 4096
	// CaptionLimit is the most characters of a media caption.
	CaptionLimit = 1024
)

// parseMode is how Telegram reads a message's text.
type parseMode int

const (
	// modePlain sends the text as written, with no parse_mode.
	modePlain parseMode = iota
	// modeMarkdownV2 sends text rendered by RenderMarkdown with parse_mode
	// MarkdownV2.
	modeMarkdownV2
)

// botAPI returns the parse_mode field of the mode, or "" to leave it out.
func (m parseMode) botAPI() string {
	if m == modeMarkdownV2 {
		return "MarkdownV2"
	}
	return ""
}

// maxParseLength is the longest incoming text parsed as Markdown; longer
// text is kept as one plain paragraph, as parsing pathological input can
// take quadratic time.
const maxParseLength = 16 << 10

func parseIncoming(md string) *markdown.Root {
	if len(md) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(md)))
	}
	return markdown.Parse(md)
}

// ApplyEntities rewrites text in standard Markdown, turning the formatting
// entities Telegram sends beside a message's text (bold, italic, code, pre,
// strikethrough and text links) into Markdown markup. Mentions, URLs and
// commands are already in the text and stay as they are.
func ApplyEntities(text string, entities []MessageEntity) string {
	runes := []rune(text)
	index := runeIndex(runes)
	var spans []entitySpan
	for _, e := range entities {
		from := min(max(e.Offset, 0), len(index)-1)
		to := min(max(e.Offset+e.Length, from), len(index)-1)
		spans = append(spans, entitySpans(e, runes, index[from], index[to])...)
	}
	if len(spans) == 0 {
		return text
	}
	// Outer spans go before those they contain. Of two that cover the same
	// text, a link is the outer, as its brackets can stand next to a word,
	// and otherwise the later one.
	slices.Reverse(spans)
	slices.SortStableFunc(spans, func(a, b entitySpan) int {
		if a.from == b.from && a.to == b.to && a.kind != b.kind {
			if a.kind == linkSpan {
				return -1
			}
			if b.kind == linkSpan {
				return 1
			}
		}
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(b.to, a.to))
	})
	var b strings.Builder
	writeSpans(&b, runes, 0, len(runes), spans, false)
	return b.String()
}

// runeIndex returns, for every offset in UTF-16 code units from 0 to the end
// of runes, the index of the rune there.
func runeIndex(runes []rune) []int {
	index := make([]int, 0, len(runes)+1)
	for i, r := range runes {
		index = append(index, i)
		if r > 0xFFFF {
			index = append(index, i)
		}
	}
	return append(index, len(runes))
}

// entitySpan is a stretch of text, from one rune to another, and the markup
// that goes around it.
type entitySpan struct {
	from, to  int
	open, end string
	kind      spanKind
}

type spanKind int

const (
	emphasisSpan spanKind = iota
	codeSpan
	linkSpan
)

// maxRepeatedURL is the most bytes that the URL of one link takes up when it
// is repeated on several lines.
const maxRepeatedURL = 2048

// entitySpans returns the spans of an entity that covers the runes between
// from and to. Emphasis and links get one for each line, as Markdown has none
// that cross a blank line or the start of a list item. Once a link's
// URL was repeated for maxRepeatedURL bytes, its other lines are only text.
func entitySpans(e MessageEntity, runes []rune, from, to int) []entitySpan {
	if from >= to {
		return nil
	}
	var marks string
	switch e.Type {
	case "code", "pre":
		return []entitySpan{codeEntity(e, runes, from, to)}
	case "bold":
		marks = "**"
	case "italic":
		marks = "*"
	case "strikethrough":
		marks = "~~"
	case "text_link":
		if e.URL == "" {
			return nil
		}
	default:
		return nil
	}
	var spans []entitySpan
	for from < to {
		end := from
		for end < to && runes[end] != '\n' {
			end++
		}
		s := entitySpan{from: from, to: end, open: marks, end: marks}
		if e.Type == "text_link" {
			s.kind = linkSpan
			if len(spans) == 0 || (len(spans)+1)*len(e.URL) <= maxRepeatedURL {
				s.open, s.end = "[", "]("+entityURL(e.URL)+")"
			}
		}
		if s.trim(runes); s.from < s.to {
			spans = append(spans, s)
		}
		from = end + 1
	}
	return spans
}

// codeEntity returns the span of a code or pre entity. Code of more than one
// line is a block, whose fences need lines of their own.
func codeEntity(e MessageEntity, runes []rune, from, to int) entitySpan {
	text := string(runes[from:to])
	s := entitySpan{from: from, to: to, kind: codeSpan}
	if e.Type == "code" && !strings.Contains(text, "\n") {
		code := inlineCode(text)
		n := (len(code) - len(text)) / 2
		s.open, s.end = code[:n], code[n+len(text):]
		return s
	}
	fence := codeFence(text)
	s.open, s.end = fence+e.Language+"\n", "\n"+fence
	if from > 0 && runes[from-1] != '\n' {
		s.open = "\n" + s.open
	}
	if to < len(runes) && runes[to] != '\n' {
		s.end += "\n"
	}
	return s
}

// entityURL returns url as a link destination.
func entityURL(url string) string {
	url = strings.ReplaceAll(url, `\`, "%5C")
	if !linktext.Balanced(url) {
		url = strings.NewReplacer("(", `\(`, ")", `\)`).Replace(url)
	}
	return url
}

// trim moves the ends of s inwards to where Markdown reads its marks: past
// white space, and for emphasis past punctuation that touches a word outside.
func (s *entitySpan) trim(runes []rune) {
	fits := func(i, outside int) bool {
		if s.kind == linkSpan {
			return !unicode.IsSpace(runes[i])
		}
		return canMark(runes[i], runeAt(runes, outside))
	}
	for s.from < s.to && !fits(s.from, s.from-1) {
		s.from++
	}
	for s.from < s.to && !fits(s.to-1, s.to) {
		s.to--
	}
}

// canMark reports whether Markdown reads an emphasis mark between inside, the
// first or last character of the emphasis, and its neighbour outside it.
func canMark(inside, outside rune) bool {
	return !unicode.IsSpace(inside) && (!isPunctuation(inside) || !isWordRune(outside))
}

func isPunctuation(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

// isWordRune reports whether r is neither white space, punctuation nor 0,
// the edge of a text.
func isWordRune(r rune) bool { return r != 0 && !unicode.IsSpace(r) && !isPunctuation(r) }

// runeAt returns the rune at i, or 0 outside runes.
func runeAt(runes []rune, i int) rune {
	if i < 0 || i >= len(runes) {
		return 0
	}
	return runes[i]
}

// writeSpans writes the text from one rune to another, with the markup of
// spans, which are sorted, around their parts of it. In a link's label, the
// characters that would end it are escaped.
func writeSpans(b *strings.Builder, runes []rune, from, to int, spans []entitySpan, label bool) {
	write := func(from, to int) {
		s := string(runes[from:to])
		if label {
			s = escapeEntityLabel(s)
		}
		b.WriteString(s)
	}
	for len(spans) > 0 {
		outer := spans[0]
		inside := 1
		for inside < len(spans) && spans[inside].from < outer.to {
			// Telegram nests entities and never crosses them.
			spans[inside].to = min(spans[inside].to, outer.to)
			inside++
		}
		nested := spans[1:inside]
		if outer.kind == emphasisSpan && outer.blocked(runes, nested) {
			outer.open, outer.end = "", ""
		}
		if last := outer.from - 1; outer.kind == linkSpan && last >= from && runes[last] == '!' {
			write(from, last)
			b.WriteString(`\!`) // "![" would start an image
		} else {
			write(from, outer.from)
		}
		b.WriteString(outer.open)
		writeSpans(b, runes, outer.from, outer.to, nested, label || outer.kind == linkSpan)
		b.WriteString(outer.end)
		from, spans = outer.to, spans[inside:]
	}
	write(from, to)
}

// blocked reports whether the marks of s would stand between a word outside
// it and the markup of a nested span, where Markdown shows them as text.
func (s entitySpan) blocked(runes []rune, nested []entitySpan) bool {
	before, after := isWordRune(runeAt(runes, s.from-1)), isWordRune(runeAt(runes, s.to))
	return slices.ContainsFunc(nested, func(n entitySpan) bool {
		return n.open != "" && n.open[:1] != s.open[:1] && (before && n.from == s.from || after && n.to == s.to)
	})
}

// escapeEntityLabel escapes the characters that would end a Markdown link
// label early.
func escapeEntityLabel(s string) string {
	return entityLabelEscaper.Replace(s)
}

var entityLabelEscaper = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, `(`, `\(`, `)`, `\)`)

// RenderMarkdown renders a Markdown tree as Telegram MarkdownV2: bold as
// *bold*, italic as _italic_, headings as bold lines, tables as code
// blocks, and every other special character escaped.
//
// See https://core.telegram.org/bots/api#markdownv2-style
func RenderMarkdown(root *markdown.Root) string {
	return strings.TrimSpace(v2Renderer{}.node(plaintext.DrawTables(root, nil)))
}

// EscapeMarkdownV2 escapes the characters MarkdownV2 reserves in normal
// text: _ * [ ] ( ) ~ ` > # + - = | { } . ! and \.
func EscapeMarkdownV2(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 128 && strings.ContainsRune(markdownV2Special, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

const markdownV2Special = "_*[]()~`>#+-=|{}.!\\"

// escapeCode escapes text inside code, where only ` and \ are special.
func escapeCode(s string) string {
	return strings.NewReplacer("`", "\\`", `\`, `\\`).Replace(s)
}

// escapeLinkURL escapes a link destination, where only ) and \ are special.
func escapeLinkURL(s string) string {
	return strings.NewReplacer(")", `\)`, `\`, `\\`).Replace(s)
}

// v2Renderer renders Markdown nodes as MarkdownV2. Its fields say what is
// open around the node: MarkdownV2 toggles bold, italic and strikethrough, so
// one inside its like would end it, and cannot nest quotes.
type v2Renderer struct {
	bold, italic, strike bool
	quote                bool
	// inLine is set for the first block of a list item, which starts after
	// the item's marker, where MarkdownV2 allows no quote.
	inLine bool
	// depth is how many list items hold the node.
	depth int
}

func (r v2Renderer) node(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Root:
		return r.blocks(n.Children, "\n\n")
	case *markdown.Paragraph:
		return r.inline(n)
	case *markdown.Text:
		return EscapeMarkdownV2(n.Value)
	case *markdown.Strong:
		return r.strong(n)
	case *markdown.Heading:
		// Telegram has no headings.
		return r.strong(n)
	case *markdown.Emphasis:
		if r.italic {
			return r.inline(n)
		}
		r.italic = true
		text := r.inline(n)
		if text == "" {
			return "" // "__" would start underlined text
		}
		return "_" + text + "_"
	case *markdown.Delete:
		if r.strike {
			return r.inline(n)
		}
		r.strike = true
		return "~" + r.inline(n) + "~"
	case *markdown.InlineCode:
		return "`" + escapeCode(n.Value) + "`"
	case *markdown.Code:
		return r.code(n.Lang, n.Value)
	case *markdown.Link:
		return v2Link(r.inline(n), markdown.PlainText(&markdown.Paragraph{Container: n.Container}), n.URL)
	case *markdown.Blockquote:
		return r.blockquote(n)
	case *markdown.List:
		return r.list(n)
	case *markdown.ListItem:
		return r.blocks(n.Children, "\n")
	case *markdown.ThematicBreak:
		return "———"
	case *markdown.Break:
		return "\n"
	case *markdown.Image:
		return v2Link(EscapeMarkdownV2(n.Alt), n.Alt, n.URL)
	case *markdown.HTML:
		// MarkdownV2 has no HTML; show it as written.
		return EscapeMarkdownV2(n.Value)
	case *markdown.Table:
		// Telegram shows pipe tables as garbled text.
		return r.code("", markdown.TableASCII(n))
	}
	return EscapeMarkdownV2(markdown.PlainText(n))
}

// v2Link writes a link whose rendered label is shown and whose plain one is
// label. Telegram opens web and Telegram addresses only, so any other, such as
// that of an email, is written out for people to use.
func v2Link(shown, label, url string) string {
	if strings.TrimSpace(shown) == "" {
		shown = ""
	}
	if absoluteURL.MatchString(url) && !hostPort.MatchString(url) && !linkable.MatchString(url) {
		plain := plainLink(label, url)
		if address, ok := strings.CutPrefix(plain, strings.TrimSpace(label)); ok && shown != "" {
			return shown + EscapeMarkdownV2(address)
		}
		return EscapeMarkdownV2(plain)
	}
	return "[" + cmp.Or(shown, EscapeMarkdownV2(url)) + "](" + escapeLinkURL(url) + ")"
}

// linkable matches the addresses that a link in a Telegram message can have.
var linkable = regexp.MustCompile(`(?i)^(?:(?:https?|tg|ton|tonsite):|//)`)

// blocks renders blocks, of which only the first can be inLine.
func (r v2Renderer) blocks(nodes []markdown.Node, sep string) string {
	parts := make([]string, len(nodes))
	rest := r
	rest.inLine = false
	for i, n := range nodes {
		if i == 0 {
			parts[i] = r.node(n)
		} else {
			parts[i] = rest.node(n)
		}
	}
	return strings.Join(parts, sep)
}

// inline renders the children of n one after another.
func (r v2Renderer) inline(n markdown.Node) string {
	out := ""
	for _, c := range markdown.Children(n) {
		s := r.node(c)
		if strings.HasPrefix(s, "_") && strings.HasSuffix(out, "_") && !endsWithOrphanBackslash(out[:len(out)-1]) {
			// Telegram reads "__" as underline. An empty bold entity keeps
			// two italics apart, as its documentation advises.
			out += "**"
		}
		out += s
	}
	return out
}

func (r v2Renderer) strong(n markdown.Node) string {
	if r.bold {
		return r.inline(n)
	}
	r.bold = true
	return "*" + r.inline(n) + "*"
}

// code renders a code block. In a quote every line starts with ">", which a
// code block would show, so there each line is code of its own.
func (r v2Renderer) code(lang, value string) string {
	if !r.quote {
		return "```" + strings.ReplaceAll(lang, "`", "") + "\n" + escapeCode(value) + "\n```"
	}
	lines := strings.Split(value, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = "`" + escapeCode(l) + "`"
		}
	}
	return strings.Join(lines, "\n")
}

// blockquote renders a quote. Where MarkdownV2 allows none, its lines start
// with a literal ">".
func (r v2Renderer) blockquote(n *markdown.Blockquote) string {
	marker := ">"
	if r.quote || r.inLine {
		marker = `\> `
	}
	r.quote, r.inLine = true, false
	lines := strings.Split(r.blocks(n.Children, "\n"), "\n")
	for i, l := range lines {
		lines[i] = marker + l
	}
	return strings.Join(lines, "\n")
}

// list renders a list, with the items of a nested one indented.
func (r v2Renderer) list(n *markdown.List) string {
	indent := strings.Repeat("  ", r.depth)
	r.depth++
	r.inLine = true
	start := max(n.Start, 1)
	items := make([]string, len(n.Children))
	for i, item := range n.Children {
		marker := `\-`
		if n.Ordered {
			marker = strconv.Itoa(start+i) + `\.`
		}
		if li, ok := item.(*markdown.ListItem); ok && li.Checked != nil {
			marker += map[bool]string{true: ` \[x\]`, false: ` \[ \]`}[*li.Checked]
		}
		items[i] = indent + marker + " " + r.node(item)
	}
	return strings.Join(items, "\n")
}

// truncate cuts rendered text to limit UTF-16 code units, ending it with
// an ellipsis. Text within the limit is returned as it is: Telegram counts
// MarkdownV2 as shown, without its marks.
//
// For MarkdownV2 the ellipsis is escaped, and the cut moves back past any
// entity or link the limit would leave open and any orphan backslash, so
// Telegram can still parse the result. When that would cost more than maxDropped
// bytes, such as a long code block, the open entities are closed instead.
func truncate(text string, limit int, mode parseMode) string {
	if fits(text, limit, mode) {
		return text
	}
	if mode != modeMarkdownV2 {
		return truncatePlain(text, limit)
	}
	const ellipsis = `\.\.\.`
	cut := iutf16.Prefix(text, limit-len(ellipsis))
	trimmed := trimMarkdownV2(cut)
	if len(cut)-len(trimmed) > maxDropped {
		trimmed = closeMarkdownV2(cut)
	}
	return trimmed + ellipsis
}

// fits reports whether truncate leaves text as it is.
func fits(text string, limit int, mode parseMode) bool {
	return iutf16.Len(text) <= limit || mode == modeMarkdownV2 && shownLen(text) <= limit
}

// maxDropped is the most text that a cut gives up to end before an entity.
const maxDropped = 100

// shownLen returns the length of MarkdownV2 text without its escapes and
// entity delimiters. It counts link URLs, which are not shown either.
func shownLen(text string) int {
	n := iutf16.Len(text)
	for delimiter, positions := range scanDelimiters(text).markers {
		for _, i := range positions {
			if strings.HasPrefix(text[i:], "```") {
				n -= len("```")
			} else {
				n -= len(delimiter)
			}
		}
	}
	for i := 0; i < len(text)-1; i++ {
		if text[i] == '\\' {
			n--
			i++ // the escaped character is shown
		}
	}
	return n
}

// closeMarkdownV2 ends the entities that a cut MarkdownV2 string leaves
// open, or drops them as trimMarkdownV2 does when the cut is inside a link.
func closeMarkdownV2(text string) string {
	// An entity cannot end on a line after a quote that it started in.
	text = strings.TrimRight(text, "\n>")
	if endsWithOrphanBackslash(text) {
		text = text[:len(text)-1]
	}
	s := scanDelimiters(text)
	if len(s.openBrackets) > s.closeBrackets {
		return trimMarkdownV2(text)
	}
	var open []int
	for _, positions := range s.markers {
		if len(positions)%2 == 1 {
			open = append(open, positions[len(positions)-1])
		}
	}
	slices.Sort(open)
	closed := text
	for _, i := range slices.Backward(open) {
		mark := text[i : i+1]
		for _, long := range []string{"```", "__"} {
			if strings.HasPrefix(text[i:], long) {
				mark = long
			}
		}
		if i+len(mark) == len(text) || strings.HasSuffix(closed, mark[:1]) {
			return trimMarkdownV2(text) // nothing inside, or marks that would merge
		}
		closed += mark
	}
	return closed
}

// trimMarkdownV2 drops the tail of a cut MarkdownV2 string that would not
// parse: an orphan trailing backslash, an entity delimiter (* _ __ ~ `)
// whose closer was cut off, and a link whose ] or (url) was cut off. It may
// drop more than strictly needed, never less.
func trimMarkdownV2(text string) string {
	for range len(text) + 1 {
		if endsWithOrphanBackslash(text) {
			text = text[:len(text)-1]
			continue
		}
		s := scanDelimiters(text)
		cut := len(text)
		for _, positions := range s.markers {
			if len(positions)%2 == 1 {
				cut = min(cut, positions[len(positions)-1])
			}
		}
		if len(s.openBrackets) > s.closeBrackets {
			cut = min(cut, s.openBrackets[len(s.openBrackets)-1])
		}
		if cut >= len(text) {
			return text
		}
		text = text[:cut]
	}
	return text
}

// endsWithOrphanBackslash reports whether text ends in an odd run of
// backslashes, whose last one escapes nothing.
func endsWithOrphanBackslash(text string) bool {
	n := 0
	for i := len(text) - 1; i >= 0 && text[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// delimiterScan is what scanDelimiters finds.
type delimiterScan struct {
	// markers are the byte positions of unescaped entity delimiters outside
	// code and link URLs, by delimiter: "*", "_", "__", "~" and "`" (which
	// also holds fences, one position each).
	markers map[string][]int
	// openBrackets are the positions of unescaped [ outside code and URLs.
	openBrackets []int
	// closeBrackets counts the ] that close a link label.
	closeBrackets int
}

// scanDelimiters collects the delimiters of a MarkdownV2 string in one
// pass. Markers inside code or inside the (url) of a link are literal text
// and are skipped.
func scanDelimiters(text string) delimiterScan {
	s := delimiterScanner{delimiterScan: delimiterScan{markers: map[string][]int{}}, text: text}
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == '\\':
			i += 2 // it escapes the character that follows
		case s.inURL:
			// A link's ] only counts once its URL closes, so a cut mid-URL
			// leaves the [ unmatched.
			if c == ')' {
				s.inURL = false
				s.closeBrackets++
			}
			i++
		case c == '`':
			i += s.backtick(i)
		case s.inFence || s.inInline:
			i++
		default:
			i += s.delimiter(i)
		}
	}
	return s.delimiterScan
}

// delimiterScanner is the state of scanDelimiters.
type delimiterScanner struct {
	delimiterScan
	text                     string
	inFence, inInline, inURL bool
}

// backtick handles the backtick at i, which starts or ends code, and returns
// how many bytes it takes up.
func (s *delimiterScanner) backtick(i int) int {
	if !s.inInline && strings.HasPrefix(s.text[i:], "```") {
		s.mark("`", i)
		s.inFence = !s.inFence
		return 3
	}
	if s.inFence {
		return 1
	}
	s.mark("`", i)
	s.inInline = !s.inInline
	if s.inInline && s.text[i:] == "``" {
		return 2 // a cut fence, not an empty code span
	}
	return 1
}

// delimiter handles the character at i, outside code and URLs, and returns
// how many bytes it takes up.
func (s *delimiterScanner) delimiter(i int) int {
	last := i == len(s.text)-1
	switch c := s.text[i]; c {
	case '[':
		s.openBrackets = append(s.openBrackets, i)
	case ']':
		if !last && s.text[i+1] == '(' {
			s.inURL = true
			return 2
		}
		if !last {
			// Telegram accepts a bare [label]; only a ] that ends the text
			// may have lost its (url) to the cut.
			s.closeBrackets++
		}
	case '_':
		if !last && s.text[i+1] == '_' {
			s.mark("__", i)
			return 2
		}
		s.mark("_", i)
	case '*', '~':
		s.mark(string(c), i)
	}
	return 1
}

func (s *delimiterScanner) mark(delimiter string, i int) {
	s.markers[delimiter] = append(s.markers[delimiter], i)
}
