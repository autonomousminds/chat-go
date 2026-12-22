package telegram

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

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

// ParseMessage parses the text of an incoming message, with its entities,
// into a Markdown tree.
func ParseMessage(text string, entities []MessageEntity) *markdown.Root {
	return parseIncoming(ApplyEntities(text, entities))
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
	units := utf16.Encode([]rune(text))
	var spans []entitySpan
	for _, e := range entities {
		from := min(max(e.Offset, 0), len(units))
		to := min(max(e.Offset+e.Length, from), len(units))
		if e.Type != "code" && e.Type != "pre" {
			// Markdown has no emphasis that starts or ends in white space.
			for from < to && unicode.IsSpace(rune(units[from])) {
				from++
			}
			for from < to && unicode.IsSpace(rune(units[to-1])) {
				to--
			}
		}
		open, end, ok := entityMarkup(e, string(utf16.Decode(units[from:to])))
		if ok && from < to {
			spans = append(spans, entitySpan{from, to, open, end, e.Type == "text_link"})
		}
	}
	if len(spans) == 0 {
		return text
	}
	// Outer spans go before those they contain. Of two that cover the same
	// text, the later one is the outer.
	slices.Reverse(spans)
	slices.SortStableFunc(spans, func(a, b entitySpan) int {
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(b.to, a.to))
	})
	var b strings.Builder
	writeSpans(&b, units, 0, len(units), spans, false)
	return b.String()
}

// entitySpan is the text an entity covers, in UTF-16 code units, and the
// markup that goes around it.
type entitySpan struct {
	from, to   int
	open, end  string
	isLinkText bool
}

// entityMarkup returns the Markdown that goes before and after the text of
// an entity, or false for one that needs none.
func entityMarkup(e MessageEntity, text string) (open, end string, ok bool) {
	switch e.Type {
	case "text_link":
		url := e.URL
		if strings.Count(url, "(") != strings.Count(url, ")") {
			url = strings.NewReplacer("(", `\(`, ")", `\)`).Replace(url)
		}
		return "[", "](" + url + ")", url != ""
	case "bold":
		return "**", "**", true
	case "italic":
		return "*", "*", true
	case "code":
		span := inlineCode(text)
		n := (len(span) - len(text)) / 2
		return span[:n], span[n+len(text):], text != ""
	case "pre":
		fence := codeFence(text)
		return fence + e.Language + "\n", "\n" + fence, true
	case "strikethrough":
		return "~~", "~~", true
	}
	return "", "", false
}

// writeSpans writes the text from one offset to another, with the markup of
// spans, which are sorted, around their parts of it. In a link's label, the
// characters that would end it are escaped.
func writeSpans(b *strings.Builder, units []uint16, from, to int, spans []entitySpan, label bool) {
	write := func(from, to int) {
		s := string(utf16.Decode(units[from:to]))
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
		write(from, outer.from)
		b.WriteString(outer.open)
		writeSpans(b, units, outer.from, outer.to, spans[1:inside], label || outer.isLinkText)
		b.WriteString(outer.end)
		from, spans = outer.to, spans[inside:]
	}
	write(from, to)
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
	return strings.TrimSpace(v2Renderer{}.node(root))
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
		return "_" + r.inline(n) + "_"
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
		return "[" + firstNonEmpty(r.inline(n), EscapeMarkdownV2(n.URL)) + "](" + escapeLinkURL(n.URL) + ")"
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
		return "[" + EscapeMarkdownV2(firstNonEmpty(n.Alt, n.URL)) + "](" + escapeLinkURL(n.URL) + ")"
	case *markdown.HTML:
		// MarkdownV2 has no HTML; show it as written.
		return EscapeMarkdownV2(n.Value)
	case *markdown.Table:
		// Telegram shows pipe tables as garbled text.
		return r.code("", markdown.TableASCII(n))
	}
	return EscapeMarkdownV2(markdown.PlainText(n))
}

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
	if iutf16.Len(text) <= limit || mode == modeMarkdownV2 && shownLen(text) <= limit {
		return text
	}
	ellipsis := "..."
	if mode == modeMarkdownV2 {
		ellipsis = `\.\.\.`
	}
	cut := iutf16.Prefix(text, limit-len(ellipsis))
	if mode == modeMarkdownV2 {
		trimmed := trimMarkdownV2(cut)
		if len(cut)-len(trimmed) > maxDropped {
			trimmed = closeMarkdownV2(cut)
		}
		cut = trimmed
	}
	return cut + ellipsis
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
	s := delimiterScan{markers: map[string][]int{}}
	inFence, inInline, inURL := false, false, false
	backslashes := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\\' {
			backslashes++
			continue
		}
		escaped := backslashes%2 == 1
		backslashes = 0
		if escaped {
			continue
		}
		if inURL {
			// A link's ] only counts once its URL closes, so a cut mid-URL
			// leaves the [ unmatched.
			if c == ')' {
				inURL = false
				s.closeBrackets++
			}
			continue
		}
		if c == '`' {
			if !inInline && strings.HasPrefix(text[i:], "```") {
				s.markers["`"] = append(s.markers["`"], i)
				inFence = !inFence
				i += 2
				continue
			}
			if inFence {
				continue
			}
			s.markers["`"] = append(s.markers["`"], i)
			// A cut that ends in two opening backticks is a cut fence, not an
			// empty code span.
			if !inInline && i+2 == len(text) && text[i+1] == '`' {
				i++
			}
			inInline = !inInline
			continue
		}
		if inFence || inInline {
			continue
		}
		switch c {
		case '[':
			s.openBrackets = append(s.openBrackets, i)
		case ']':
			if i+1 < len(text) && text[i+1] == '(' {
				inURL = true
				i++
			} else if i < len(text)-1 {
				// Telegram accepts a bare [label]; only a ] that ends the text
				// may have lost its (url) to the cut.
				s.closeBrackets++
			}
		case '_':
			if i+1 < len(text) && text[i+1] == '_' {
				s.markers["__"] = append(s.markers["__"], i)
				i++
			} else {
				s.markers["_"] = append(s.markers["_"], i)
			}
		case '*', '~':
			s.markers[string(c)] = append(s.markers[string(c)], i)
		}
	}
	return s
}
