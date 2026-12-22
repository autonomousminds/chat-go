package markdown

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// StringifyOptions changes how String writes Markdown.
type StringifyOptions struct {
	// Bullet is the marker of unordered list items: '*' (the default), '-'
	// or '+'.
	Bullet byte
	// Emphasis is the emphasis marker: '*' (the default) or '_'.
	Emphasis byte
	// Handlers replace the writer for the node kinds they are keyed by, such
	// as "strong". A handler is responsible for its own escaping; it can call
	// back into w to write children.
	Handlers map[string]func(w *Writer, n Node) string
}

// String writes the tree as GitHub Flavored Markdown.
func String(n Node, opts ...StringifyOptions) string {
	var o StringifyOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Bullet == 0 {
		o.Bullet = '*'
	}
	if o.Emphasis == 0 {
		o.Emphasis = '*'
	}
	w := &Writer{opts: o}
	return w.Node(n) + "\n"
}

// A Writer writes Markdown for String and for the custom handlers passed to
// it.
type Writer struct {
	opts StringifyOptions
}

// Node returns the Markdown for n.
func (w *Writer) Node(n Node) string {
	if h, ok := w.opts.Handlers[n.Kind()]; ok {
		return h(w, n)
	}
	switch n := n.(type) {
	case *Root:
		return w.Blocks(n.Children)
	case *Paragraph:
		return w.inline(n.Children, true)
	case *Heading:
		return strings.TrimRight(strings.Repeat("#", max(1, min(6, n.Depth)))+" "+w.heading(n), " ")
	case *ThematicBreak:
		return "***"
	case *Blockquote:
		return prefixLines(w.Blocks(n.Children), "> ", ">")
	case *List:
		return w.list(n, false)
	case *ListItem:
		return w.Blocks(n.Children)
	case *Code:
		return fence(n)
	case *HTML:
		return n.Value
	case *Text:
		return escapeText(n.Value, true, strings.Count(n.Value, "~") > 1)
	case *Emphasis:
		return wrap(w.Inline(n.Children), w.emphasisMarker(n))
	case *Strong:
		return wrap(w.Inline(n.Children), strings.Repeat(string(w.opts.Emphasis), 2))
	case *Delete:
		return wrap(w.Inline(n.Children), "~~")
	case *InlineCode:
		return codeSpan(n.Value)
	case *Break:
		return "\\\n"
	case *Link:
		if address, ok := autolink(n); ok {
			return "<" + address + ">"
		}
		return "[" + w.Inline(n.Children) + "](" + destination(n.URL) + title(n.Title) + ")"
	case *Image:
		return "![" + escapeText(n.Alt, false, true) + "](" + destination(n.URL) + title(n.Title) + ")"
	case *Table:
		return w.table(n)
	case *TableRow, *TableCell:
		return w.Inline(Children(n))
	}
	return ""
}

// emphasisMarker returns the marker for n. Emphasis right inside emphasis
// takes the other one, since "**a**" is strong.
func (w *Writer) emphasisMarker(n *Emphasis) string {
	nested := false
	if last := len(n.Children) - 1; last >= 0 {
		_, first := n.Children[0].(*Emphasis)
		_, final := n.Children[last].(*Emphasis)
		nested = first || final
	}
	if nested == (w.opts.Emphasis == '*') {
		return "_"
	}
	return "*"
}

// Blocks writes block nodes separated by blank lines.
func (w *Writer) Blocks(nodes []Node) string { return w.blocks(nodes, true) }

// Inline writes inline nodes one after another.
func (w *Writer) Inline(nodes []Node) string { return w.inline(nodes, false) }

// blocks writes block nodes. Unless they are spread, only the blank lines
// that keep two blocks from merging are written.
func (w *Writer) blocks(nodes []Node, spread bool) string {
	var b strings.Builder
	var previous Node
	alternate := false
	for _, n := range nodes {
		if previous != nil {
			b.WriteString("\n")
			if spread || !canFollow(previous, n) {
				b.WriteString("\n")
			}
		}
		// Two lists of the same kind in a row need different markers, or
		// they would read as one.
		list, isList := n.(*List)
		last, wasList := previous.(*List)
		alternate = isList && wasList && list.Ordered == last.Ordered && !alternate
		if alternate && !w.custom(n) {
			b.WriteString(w.list(list, true))
		} else {
			b.WriteString(w.Node(n))
		}
		previous = n
	}
	return b.String()
}

// canFollow reports whether next can start on the line after previous
// without becoming part of it.
func canFollow(previous, next Node) bool {
	switch previous.(type) {
	case *HTML, *Table:
		return false
	case *Heading, *Code, *ThematicBreak:
		return true
	}
	switch next := next.(type) {
	case *List:
		// Only a list that starts at 1 can interrupt a paragraph.
		_, afterList := previous.(*List)
		return !afterList && (!next.Ordered || next.Start == 1)
	case *Code, *Heading:
		return true
	case *Blockquote:
		_, afterQuote := previous.(*Blockquote)
		return !afterQuote
	}
	return false
}

// inline writes inline nodes one after another. lineStart is whether they
// start a line of the document, where a character such as "-" could begin a
// block.
func (w *Writer) inline(nodes []Node, lineStart bool) string {
	nodes = w.joinEmphasis(nodes)
	written := make([]string, len(nodes)) // text needs to know what is around it
	for i, n := range nodes {
		if _, isText := n.(*Text); !isText || w.custom(n) {
			written[i] = w.Node(n)
		}
	}
	tildes := 0
	for _, n := range nodes {
		if t, ok := n.(*Text); ok {
			tildes += strings.Count(t.Value, "~")
		}
	}
	var b strings.Builder
	last := ""    // the previous node as written
	bang := false // whether a "!" is held back
	for i, n := range nodes {
		s := written[i]
		switch t, isText := n.(*Text); {
		case isText && !w.custom(n):
			s = escapeText(t.Value, lineStart && b.Len() == 0 || strings.HasSuffix(last, "\n"), tildes > 1)
			s = w.besideEmphasis(s, nodes, written, i)
		case n.Kind() == "break" && i == len(nodes)-1:
			s = "" // with nothing after it, a break would read as a backslash
		}
		if s == "" {
			continue
		}
		last = s
		if bang {
			// Keep "!" and a link from reading as an image.
			if n.Kind() == "link" && s[0] == '[' {
				b.WriteByte('\\')
			}
			b.WriteByte('!')
			bang = false
		}
		if i+1 < len(nodes) && nodes[i+1].Kind() == "link" {
			s, bang = strings.CutSuffix(s, "!")
		}
		b.WriteString(s)
	}
	if bang {
		b.WriteByte('!')
	}
	return b.String()
}

// besideEmphasis returns s, the text of nodes[i] as written, with what would
// keep the markers of an emphasised neighbour from working encoded.
func (w *Writer) besideEmphasis(s string, nodes []Node, written []string, i int) string {
	if i > 0 && w.emphasises(nodes[i-1]) {
		s = encodeFirst(s, written[i-1])
	}
	if i+1 < len(nodes) && w.emphasises(nodes[i+1]) {
		s = encodeLast(s, written[i+1])
	}
	return s
}

// joinEmphasis makes one node of neighbours that are formatted alike, since
// the markers between them, as in "**a****b**", would read as text. It leaves
// the tree as it is.
func (w *Writer) joinEmphasis(nodes []Node) []Node {
	out := make([]Node, 0, len(nodes))
	for _, n := range nodes {
		last := len(out) - 1
		if last < 0 || !w.emphasises(n) || out[last].Kind() != n.Kind() || codeMeets(out[last], n) {
			out = append(out, n)
			continue
		}
		children := slices.Concat(Children(out[last]), Children(n))
		switch n.(type) {
		case *Strong:
			out[last] = B(children...)
		case *Emphasis:
			out[last] = I(children...)
		case *Delete:
			out[last] = S(children...)
		}
	}
	return out
}

// codeMeets reports whether a ends and b starts in inline code. Without the
// markers between them their backticks would run together and the two read as one.
func codeMeets(a, b Node) bool {
	end, start := Children(a), Children(b)
	if len(end) == 0 || len(start) == 0 {
		return false
	}
	return end[len(end)-1].Kind() == "inlineCode" && start[0].Kind() == "inlineCode"
}

// emphasises reports whether the Writer puts emphasis markers around n.
func (w *Writer) emphasises(n Node) bool {
	switch n.(type) {
	case *Strong, *Emphasis, *Delete:
		return !w.custom(n)
	}
	return false
}

// custom reports whether a handler replaces the Writer for nodes like n.
func (w *Writer) custom(n Node) bool {
	_, ok := w.opts.Handlers[n.Kind()]
	return ok
}

// heading writes the content of a heading, which must stay on one line.
func (w *Writer) heading(n *Heading) string {
	s := oneLine(w.Inline(n.Children))
	// "#"s that end the line would read as the heading's closing sequence.
	if text := strings.TrimRight(s, "#"); text != s && (text == "" || strings.HasSuffix(text, " ")) {
		s = s[:len(s)-1] + `\#`
	}
	return s
}

func (w *Writer) list(n *List, alternate bool) string {
	bullet, delimiter := w.opts.Bullet, "."
	if alternate {
		delimiter = ")"
		if bullet == '-' {
			bullet = '*'
		} else {
			bullet = '-'
		}
	}
	var b strings.Builder
	for i, item := range n.Children {
		if i > 0 {
			b.WriteString("\n")
			if n.Spread {
				b.WriteString("\n")
			}
		}
		marker := string(bullet) + " "
		if n.Ordered {
			marker = strconv.Itoa(n.Start+i) + delimiter + " "
		}
		indent := strings.Repeat(" ", len(marker))
		var content string
		if li, ok := item.(*ListItem); ok {
			content = w.blocks(li.Children, li.Spread)
			if strings.HasPrefix(content, "***") && li.Children[0].Kind() == "thematicBreak" {
				// "* ***" would be a rule outside the list.
				content = "___" + strings.TrimPrefix(content, "***")
			}
			if li.Checked != nil && (len(li.Children) == 0 || li.Children[0].Kind() == "paragraph") {
				// Before any other block, the checkbox would keep the
				// block's own markup from starting a line.
				content = map[bool]string{true: "[x] ", false: "[ ] "}[*li.Checked] + content
			}
		} else {
			content = w.Node(item)
		}
		if content == "" {
			marker = strings.TrimRight(marker, " ")
		}
		b.WriteString(marker + strings.TrimPrefix(prefixLines(content, indent, ""), indent))
	}
	return b.String()
}

func (w *Writer) table(n *Table) string {
	rows := make([][]string, 0, len(n.Children))
	cols := len(n.Align)
	for _, row := range n.Children {
		var cells []string
		for _, cell := range Children(row) {
			cells = append(cells, strings.ReplaceAll(oneLine(w.Inline(Children(cell))), "|", `\|`))
		}
		cols = max(cols, len(cells))
		rows = append(rows, cells)
	}
	if len(rows) == 0 || cols == 0 {
		return ""
	}
	widths := make([]int, cols)
	for i := range widths {
		widths[i] = 3
	}
	for _, row := range rows {
		for i, c := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	line := func(cells []string) string {
		var b strings.Builder
		b.WriteString("|")
		for i := range cols {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			b.WriteString(" " + c + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c)) + " |")
		}
		return b.String()
	}
	out := []string{line(rows[0])}
	var delim strings.Builder
	delim.WriteString("|")
	for i := range cols {
		a := AlignNone
		if i < len(n.Align) {
			a = n.Align[i]
		}
		d := strings.Repeat("-", widths[i])
		switch a {
		case AlignLeft:
			d = ":" + d[1:]
		case AlignRight:
			d = d[1:] + ":"
		case AlignCenter:
			d = ":" + d[2:] + ":"
		}
		delim.WriteString(" " + d + " |")
	}
	out = append(out, delim.String())
	for _, r := range rows[1:] {
		out = append(out, line(r))
	}
	return strings.Join(out, "\n")
}

func fence(n *Code) string {
	info := n.Lang
	if n.Meta != "" {
		info += " " + n.Meta
	}
	tick := "`"
	if strings.Contains(info, tick) {
		tick = "~" // the only fence whose first line may hold a "`"
	}
	marker := strings.Repeat(tick, 3)
	for strings.Contains(n.Value, marker) {
		marker += tick
	}
	return marker + info + "\n" + n.Value + "\n" + marker
}

// wrap puts marker around s. White space at either end goes outside, since
// "** bold **" is not bold.
func wrap(s, marker string) string {
	content := strings.TrimFunc(s, unicode.IsSpace)
	if content == "" {
		return s
	}
	start := strings.Index(s, content)
	return s[:start] + marker + content + marker + s[start+len(content):]
}

// encodeFirst writes the first letter of text as a character reference if it
// would keep the markers that end emphasis, the node before it as written,
// from closing: "**a:**b" is not bold.
func encodeFirst(text, emphasis string) string {
	if text == "" || emphasis == "" {
		return text
	}
	marker := emphasis[len(emphasis)-1:]
	inside, _ := utf8.DecodeLastRuneInString(strings.TrimRight(emphasis, marker))
	r, size := utf8.DecodeRuneInString(text)
	if !blocksMarker(r, marker, inside) {
		return text
	}
	return fmt.Sprintf("&#x%X;", r) + text[size:]
}

// encodeLast is encodeFirst for the last letter of text and the markers that
// start the emphasis after it, as in "a**(b)**".
func encodeLast(text, emphasis string) string {
	if text == "" || emphasis == "" {
		return text
	}
	marker := emphasis[:1]
	inside, _ := utf8.DecodeRuneInString(strings.TrimLeft(emphasis, marker))
	r, size := utf8.DecodeLastRuneInString(text)
	if !blocksMarker(r, marker, inside) {
		return text
	}
	return text[:len(text)-size] + fmt.Sprintf("&#x%X;", r)
}

// blocksMarker reports whether an emphasis marker has no effect between outside
// and the character on its inner side.
func blocksMarker(outside rune, marker string, inside rune) bool {
	if !strings.ContainsAny(marker, "*_~") || outside == utf8.RuneError || unicode.IsSpace(outside) || isPunct(outside) {
		return false
	}
	return marker == "_" || isPunct(inside)
}

// oneLine joins the lines of written inline content with spaces.
func oneLine(s string) string {
	return strings.NewReplacer("\\\n", " ", "\n", " ").Replace(s)
}

// codeSpan wraps value in enough backticks that none inside close it early.
func codeSpan(value string) string {
	if value == "" {
		return ""
	}
	longest, run := 0, 0
	for _, r := range value {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	ticks := strings.Repeat("`", longest+1)
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") ||
		(len(value) > 1 && value[0] == ' ' && value[len(value)-1] == ' ' && strings.TrimSpace(value) != "") {
		value = " " + value + " "
	}
	return ticks + value + ticks
}

// escapeText escapes the characters of a text node that Markdown would
// otherwise read as markup. lineStart is whether the text starts a line,
// and strikes whether two "~" could pair up.
func escapeText(s string, lineStart, strikes bool) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if i < len(lines)-1 {
			line = strings.TrimRight(line, " \t") // two spaces would break the line
		}
		if i == 0 && !lineStart {
			lines[i] = escapeInline(line, strikes)
			continue
		}
		// White space that starts a line is not shown, and four spaces would
		// make it code.
		line = strings.TrimLeft(line, " \t")
		if at := blockMarker(line); at >= 0 {
			lines[i] = line[:at] + `\` + line[at:at+1] + escapeInline(line[at+1:], strikes)
		} else {
			lines[i] = escapeInline(line, strikes)
		}
	}
	return strings.Join(lines, "\n")
}

// blockMarker returns the index of the character to escape to stop line
// from starting a block, such as the "." of "1. one", or -1. It leaves the
// characters that escapeInline always escapes to it.
func blockMarker(line string) int {
	if line == "" {
		return -1
	}
	endsMarker := func(i int) bool { return i == len(line) || line[i] == ' ' || line[i] == '\t' }
	switch c := line[0]; c {
	case '>':
		return 0
	case '#':
		n := len(line) - len(strings.TrimLeft(line, "#"))
		if n <= 6 && endsMarker(n) {
			return 0
		}
	case '-', '+', '=', '|', ':':
		if (c == '-' || c == '+') && endsMarker(1) {
			return 0
		}
		// The underline of a heading or of a table's header row.
		if strings.ContainsAny(line, "-=") && strings.Trim(line, "-=|: \t") == "" {
			return 0
		}
	default:
		n := 0
		for n < len(line) && isASCIIDigit(line[n]) {
			n++
		}
		if 0 < n && n <= 9 && n < len(line) && (line[n] == '.' || line[n] == ')') && endsMarker(n+1) {
			return n
		}
	}
	return -1
}

// escapeInline escapes the inline markup in one line of text.
func escapeInline(s string, strikes bool) string {
	var b strings.Builder
	done := 0
	for _, at := range githubLabel.FindAllStringIndex(s, -1) {
		if rest := s[at[1]:]; strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, "[") {
			continue // it would be a link
		}
		b.WriteString(escapeMarkup(s[done:at[0]], strikes))
		b.WriteString(s[at[0]:at[1]])
		done = at[1]
	}
	b.WriteString(escapeMarkup(s[done:], strikes))
	return b.String()
}

func escapeMarkup(s string, strikes bool) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		var before, after rune // 0 at the ends, where the neighbour is unknown
		if i > 0 {
			before = runes[i-1]
		}
		if i+1 < len(runes) {
			after = runes[i+1]
		}
		escape := false
		switch r {
		case '*', '`', '[', ']', '<':
			escape = true
		case '\\':
			escape = after == 0 || isASCIIPunct(after)
		case '_':
			// Inside a word, as in snake_case, it cannot open emphasis.
			escape = !isWordRune(before) || !isWordRune(after)
		case '~':
			escape = after == 0 || strikes && !(before == ' ' && after == ' ')
		case '&':
			escape = looksLikeEntity(runes[i:])
		}
		if escape {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// githubLabel matches a footnote reference such as "[^1]", and the "[!NOTE]"
// that makes a GitHub block quote an alert. Parse keeps both as text, and
// escaping them would break them.
var githubLabel = regexp.MustCompile(`\[\^[\w-]+\]|^\[!(?:NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]`)

func looksLikeEntity(rs []rune) bool {
	for i := 1; i < len(rs) && i < 33; i++ {
		switch r := rs[i]; {
		case r == ';':
			return i > 1
		case r == '#' && i == 1, unicode.IsLetter(r), unicode.IsDigit(r):
		default:
			return false
		}
	}
	return false
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func isASCIIPunct(r rune) bool { return r < utf8.RuneSelf && isPunct(r) }

// autolink returns what to write between "<" and ">" for a link that shows
// its own address, and whether n is one.
func autolink(n *Link) (string, bool) {
	if n.Title != "" || len(n.Children) != 1 {
		return "", false
	}
	label, ok := n.Children[0].(*Text)
	if !ok {
		return "", false
	}
	return label.Value, label.Value == n.URL && uriAutolink.MatchString(n.URL) ||
		"mailto:"+label.Value == n.URL && emailAutolink.MatchString(label.Value)
}

// The addresses CommonMark allows in an autolink.
var (
	uriAutolink   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]{1,31}:[^\x00-\x20\x7f<>]*$`)
	emailAutolink = regexp.MustCompile("^[a-zA-Z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*$")
)

func destination(url string) string {
	url = escapeQuoted(url, "<>")
	url = strings.NewReplacer("\n", "%0A", "\r", "%0D").Replace(url)
	if url == "" || strings.ContainsAny(url, " ()<>\t") {
		return "<" + url + ">"
	}
	return url
}

func title(t string) string {
	if t == "" {
		return ""
	}
	// A blank line would end the paragraph the title is in.
	for strings.Contains(t, "\n\n") {
		t = strings.ReplaceAll(t, "\n\n", "\n")
	}
	return ` "` + escapeQuoted(t, `"`) + `"`
}

// escapeQuoted escapes delimiters in s, a link's destination or title, and
// what would read as an escape or a character reference.
func escapeQuoted(s, delimiters string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if strings.ContainsRune(delimiters, r) ||
			r == '\\' && (i+1 == len(runes) || isASCIIPunct(runes[i+1])) ||
			r == '&' && looksLikeEntity(runes[i:]) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// prefixLines puts prefix before every line of s, and blank before empty
// lines.
func prefixLines(s, prefix, blank string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l == "" {
			lines[i] = blank
		} else {
			lines[i] = prefix + l
		}
	}
	return strings.Join(lines, "\n")
}
