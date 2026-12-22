package markdown

import (
	"fmt"
	"maps"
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
	w := &Writer{opts: o, emphasised: map[byte]int{}}
	return w.Node(n) + "\n"
}

// A Writer writes Markdown for String and for the custom handlers passed to
// it.
type Writer struct {
	opts StringifyOptions
	// Whether the node being written is, or may be put, in one.
	strong, emphasis, deleted, link bool
	// Whether the node is in a heading or table cell, which take one line.
	oneLine bool
	// Whether the text around has more than one "~", which could pair up.
	tildes bool
	// How many bold and italic nodes were written with each marker.
	emphasised map[byte]int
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
		return w.text(n.Value, true, w.deleted || w.tildes || strings.Count(n.Value, "~") > 1)
	case *Emphasis:
		defer set(&w.emphasis)()
		return w.emphasise(n.Children, 1)
	case *Strong:
		defer set(&w.strong)()
		return w.emphasise(n.Children, 2)
	case *Delete:
		defer set(&w.deleted)()
		return wrap(w.Inline(n.Children), "~~")
	case *InlineCode:
		return codeSpan(n.Value)
	case *Break:
		if w.oneLine {
			return " "
		}
		return "\\\n"
	case *Link:
		if address, ok := autolink(n); ok {
			return "<" + address + ">"
		}
		defer set(&w.link)()
		return "[" + dropBlankLines(w.Inline(n.Children)) + "](" + destination(n.URL) + title(n.Title) + ")"
	case *Image:
		return "![" + dropBlankLines(w.text(n.Alt, false, true)) + "](" + destination(n.URL) + title(n.Title) + ")"
	case *Table:
		return w.table(n)
	case *TableRow, *TableCell:
		// Written on its own, a cell is text for anywhere, also for a label.
		defer set(&w.link)()
		return w.Inline(Children(n))
	}
	return ""
}

// emphasise writes nodes between markers of size characters. The markers of
// emphasis at an end of the text join them, and then the next ones inside could
// close the wrong pair, as in "***a**b**c**d*". The other character keeps them
// apart.
func (w *Writer) emphasise(nodes []Node, size int) string {
	marker := w.opts.Emphasis
	before := w.emphasised[marker]
	s := w.Inline(nodes)
	text := strings.TrimSpace(s)
	atStart := strings.HasPrefix(text, string(marker))
	atEnd := strings.HasSuffix(text, string(marker)) && !escapedAt(text, len(text)-1)
	if (atStart || atEnd) && w.emphasised[marker]-before > 1 {
		marker = w.otherEmphasis().opts.Emphasis
	}
	w.emphasised[marker]++
	return wrap(s, strings.Repeat(string(marker), size))
}

// set sets on, and returns a function that puts back what it was.
func set(on *bool) (reset func()) {
	outer := *on
	*on = true
	return func() { *on = outer }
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
		// Two lists of the same kind in a row need different markers, or
		// they would read as one.
		list, isList := n.(*List)
		last, wasList := previous.(*List)
		other := isList && wasList && list.Ordered == last.Ordered && !alternate
		var s string
		if other && !w.custom(n) {
			s = w.list(list, true)
		} else {
			s = w.Node(n)
		}
		if s == "" {
			continue // blank lines at the start of a list item would end it
		}
		if previous != nil {
			b.WriteString("\n")
			if spread || !canFollow(previous, n) {
				b.WriteString("\n")
			}
		}
		b.WriteString(s)
		alternate = other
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
	nodes = w.joinAlike(w.linkAddresses(w.breaksOut(w.flatten(nodes))))
	if countTildes(nodes) > 1 {
		defer set(&w.tildes)()
	}
	written := w.writeMarkup(nodes) // text needs to know what is around it
	var b strings.Builder
	last := ""    // the previous node as written
	bang := false // whether a "!" is held back
	for i, n := range nodes {
		s := written[i]
		startsLine := lineStart && b.Len() == 0 || strings.HasSuffix(last, "\n")
		switch t, isText := n.(*Text); {
		case isText && !w.custom(n):
			s = w.text(t.Value, startsLine, w.tildes || w.deleted)
			s = w.besideEmphasis(s, nodes, written, i)
		case n.Kind() == "break" && isBlank(nodes[i+1:]):
			s = "" // with nothing after it, a break would read as a backslash
			if w.link {
				s = " " // the text after the link follows
			}
		case startsLine && w.emphasises(n):
			s = strings.TrimLeft(s, " \t\n") // as for text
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

// countTildes returns how many "~" the text of nodes has.
func countTildes(nodes []Node) int {
	count := 0
	for _, n := range nodes {
		if t, ok := n.(*Text); ok {
			count += strings.Count(t.Value, "~")
		}
		count += countTildes(Children(n))
	}
	return count
}

// writeMarkup returns nodes as written, with "" for text.
func (w *Writer) writeMarkup(nodes []Node) []string {
	written := make([]string, len(nodes))
	for i, n := range nodes {
		if _, isText := n.(*Text); isText && !w.custom(n) {
			continue
		}
		if i == 0 || !w.emphasises(n) || !w.emphasises(nodes[i-1]) {
			written[i] = w.Node(n)
			continue
		}
		before := maps.Clone(w.emphasised)
		written[i] = w.Node(n)
		nested := w.emphasised[w.opts.Emphasis]-before[w.opts.Emphasis] > 1
		if markersMeet(written[i-1], written[i], nested) {
			clear(w.emphasised) // what is written again counts once
			maps.Copy(w.emphasised, before)
			written[i] = w.otherEmphasis().Node(n)
		}
	}
	return written
}

// besideEmphasis returns s, the text of nodes[i] as written, with what would
// keep the markers of an emphasised neighbour from working encoded.
func (w *Writer) besideEmphasis(s string, nodes []Node, written []string, i int) string {
	if i > 0 && w.emphasises(nodes[i-1]) {
		s = encodeFirst(s, written[i-1])
		if strings.HasPrefix(s, "~") && strings.HasSuffix(written[i-1], "~") {
			s = `\` + s // it would make the marker longer
		}
	}
	if i+1 < len(nodes) && w.emphasises(nodes[i+1]) {
		s = encodeLast(s, written[i+1])
	}
	return s
}

// flatten returns nodes without the formatting that shows nothing: formatting
// inside the same formatting, such as bold in bold, and formatting without
// content. "**a**b**c**" is not bold all through, and "****" is text. Like the
// functions below, it leaves the tree as it is.
func (w *Writer) flatten(nodes []Node) []Node {
	if !slices.ContainsFunc(nodes, w.redundant) {
		return nodes
	}
	out := make([]Node, 0, len(nodes))
	for _, n := range nodes {
		if w.redundant(n) {
			out = append(out, w.flatten(Children(n))...)
		} else {
			out = append(out, n)
		}
	}
	return mergeText(out)
}

// redundant reports whether n shows nothing that its content alone, or the
// formatting around it, does not.
func (w *Writer) redundant(n Node) bool {
	if w.custom(n) {
		return false
	}
	switch n := n.(type) {
	case *Strong:
		return w.strong || isBlank(n.Children)
	case *Emphasis:
		return w.emphasis || isBlank(n.Children)
	case *Delete:
		return w.deleted || isBlank(n.Children)
	case *InlineCode:
		return n.Value == ""
	}
	return false
}

// breaksOut moves the line breaks and white space at either end of emphasised
// nodes out of them, since a marker does not work next to one.
func (w *Writer) breaksOut(nodes []Node) []Node {
	if !slices.ContainsFunc(nodes, w.emphasises) {
		return nodes
	}
	var out []Node
	for _, n := range nodes {
		if !w.emphasises(n) {
			out = append(out, n)
			continue
		}
		children := w.breaksOut(Children(n))
		start, end := 0, len(children)
		for start < end && isBlank(children[start:start+1]) {
			start++
		}
		for end > start && isBlank(children[end-1:end]) {
			end--
		}
		out = append(out, children[:start]...)
		if start < end {
			out = append(out, emphasisLike(n, children[start:end]))
		}
		out = append(out, children[end:]...)
	}
	return out
}

// joinAlike makes one node of neighbours that are formatted alike, since the
// markers between them, as in "**a****b**", would read as text. Inline code
// stays apart where other markers can tell two emphasised nodes apart.
func (w *Writer) joinAlike(nodes []Node) []Node {
	out := make([]Node, 0, len(nodes))
	for _, n := range nodes {
		last := len(out) - 1
		if last < 0 || w.custom(n) || out[last].Kind() != n.Kind() || n.Kind() != "delete" && codeMeets(out[last], n) {
			out = append(out, n)
			continue
		}
		switch n := n.(type) {
		case *Strong, *Emphasis, *Delete:
			out[last] = emphasisLike(n, mergeText(slices.Concat(Children(out[last]), Children(n))))
		case *InlineCode:
			out[last] = C(Value(out[last]) + n.Value)
		default:
			out = append(out, n)
		}
	}
	return out
}

// emphasisLike returns a node of the kind of n, which is bold, italic or struck
// through, that holds children.
func emphasisLike(n Node, children []Node) Node {
	switch n.(type) {
	case *Strong:
		return B(children...)
	case *Delete:
		return S(children...)
	}
	return I(children...)
}

// codeMeets reports whether a ends and b starts in inline code.
func codeMeets(a, b Node) bool {
	end, start := Children(a), Children(b)
	if len(end) == 0 || len(start) == 0 {
		return false
	}
	return end[len(end)-1].Kind() == "inlineCode" && start[0].Kind() == "inlineCode"
}

// linkAddresses makes links of the addresses in the text of nodes that cannot
// be written as text. Bare, an address goes on up to the next space, so an
// escape in it or right after it, the "\\" of a line break and the markup of
// what follows would become a part of it.
func (w *Writer) linkAddresses(nodes []Node) []Node {
	if _, custom := w.opts.Handlers["link"]; custom || w.link || !hasAddress(nodes) {
		return nodes
	}
	return w.linkRunOn(nodes, false)
}

// hasAddress reports whether there may be an address in the text of nodes.
func hasAddress(nodes []Node) bool {
	return slices.ContainsFunc(nodes, func(n Node) bool {
		return urlStart.MatchString(Value(n)) || hasAddress(Children(n))
	})
}

// linkRunOn is linkAddresses for nodes with something after them. runsOn is
// whether an address that ends nodes would go on in it.
func (w *Writer) linkRunOn(nodes []Node, runsOn bool) []Node {
	var linked []Node
	for at, n := range slices.Backward(nodes) {
		switch t := n.(type) {
		case *Text:
			// The first letter of an address may be encoded there.
			afterEmphasis := at > 0 && w.emphasises(nodes[at-1])
			parts := linkMatches(t.Value, urlStart, urlAt)
			for i, part := range slices.Backward(parts) {
				s := PlainText(part)
				escaped := escapeMarkup(s, true)
				if !runsOn && escaped == s && (i > 0 || !afterEmphasis) {
					parts[i] = T(s)
				}
				runsOn = addressRunsOn(escaped, runsOn)
			}
			parts = mergeText(parts)
			slices.Reverse(parts)
			linked = append(linked, parts...)
			continue
		case *Strong, *Emphasis, *Delete:
			if w.emphasises(n) {
				n = emphasisLike(n, w.linkRunOn(Children(n), runsOn))
			}
			runsOn = true
		case *Link:
			_, runsOn = autolink(t)
			runsOn = !runsOn // a "<" ends an address
		case *HTML:
			runsOn = false
		default:
			runsOn = true
		}
		linked = append(linked, n)
	}
	slices.Reverse(linked)
	return linked
}

// addressRunsOn reports whether an address right before s, which is text as
// written, would go on in it. Punctuation does not tell: that depends on
// whether it would in what comes after s. GitHub ends an address only at ASCII
// white space, not at a no-break space.
func addressRunsOn(s string, after bool) bool {
	rest := strings.TrimLeft(s, trailing)
	if rest == "" {
		return after
	}
	return !isSpace(rest[0])
}

// markersMeet reports whether the markers of a and b, two emphasised nodes as
// written, would run together and one of them not work: the "***" of
// "**a***`b`*" closes and opens nothing, nor does "_" between two letters. In
// a longer run CommonMark may pair the markers another way, and also where b
// has nested emphasis with the same marker, as in "**a***b**c***".
func markersMeet(a, b string, nested bool) bool {
	if a == "" || b == "" || a[len(a)-1] != b[0] || b[0] != '*' && b[0] != '_' {
		return false
	}
	run := len(a) - len(strings.TrimRight(a, b[:1])) + runLen(b, 0)
	if b[0] == '_' || run > 3 || nested {
		return true
	}
	before, _ := utf8.DecodeLastRuneInString(strings.TrimRight(a, b[:1]))
	after, _ := utf8.DecodeRuneInString(strings.TrimLeft(b, b[:1]))
	return isPunct(before) || isPunct(after)
}

// otherEmphasis returns a Writer like w that uses the other emphasis marker.
func (w *Writer) otherEmphasis() *Writer {
	other := *w
	other.opts.Emphasis = '*'
	if w.opts.Emphasis == '*' {
		other.opts.Emphasis = '_'
	}
	return &other
}

// emphasises reports whether the Writer puts emphasis markers around n.
func (w *Writer) emphasises(n Node) bool {
	switch n.(type) {
	case *Strong, *Emphasis, *Delete:
		return !w.custom(n)
	}
	return false
}

// isBlank reports whether nodes show nothing.
func isBlank(nodes []Node) bool {
	for _, n := range nodes {
		switch n := n.(type) {
		case *Text:
			if strings.TrimSpace(n.Value) != "" {
				return false
			}
		case *Strong, *Emphasis, *Delete:
			if !isBlank(Children(n)) {
				return false
			}
		case *Break:
		default:
			return false
		}
	}
	return true
}

// custom reports whether a handler replaces the Writer for nodes like n.
func (w *Writer) custom(n Node) bool {
	_, ok := w.opts.Handlers[n.Kind()]
	return ok
}

// heading writes the content of a heading, which must stay on one line.
func (w *Writer) heading(n *Heading) string {
	defer set(&w.oneLine)()
	s := strings.TrimSpace(oneLine(w.Inline(n.Children)))
	// "#"s that end the line would read as the heading's closing sequence.
	if text := strings.TrimRight(s, "#"); text != s && (text == "" || isSpace(text[len(text)-1])) {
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
			children := w.dropBlank(li.Children)
			content = w.blocks(children, li.Spread)
			if strings.HasPrefix(content, "***") && children[0].Kind() == "thematicBreak" {
				// "* ***" would be a rule outside the list.
				content = "___" + strings.TrimPrefix(content, "***")
			}
			if li.Checked != nil {
				if len(children) > 0 && children[0].Kind() != "paragraph" {
					// The block needs a line of its own, and a checkbox text
					// beside it: a no-break space, which shows in no format.
					content = "\u00a0\n\n" + content
				}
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

// dropBlank returns the children of a list item without the blank paragraphs
// they start with.
func (w *Writer) dropBlank(children []Node) []Node {
	for len(children) > 0 && children[0].Kind() == "paragraph" && !w.custom(children[0]) && isBlank(Children(children[0])) {
		children = children[1:]
	}
	return children
}

func (w *Writer) table(n *Table) string {
	defer set(&w.oneLine)()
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
	info = oneLine(escapeQuoted(info, ""))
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
	return s[:start] + marker + dropBlankLines(content) + marker + s[start+len(content):]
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
	after := text[size:]
	if strings.HasPrefix(after, "_") {
		after = `\` + after // it is no longer inside a word
	}
	if startsURL(after) {
		// It is no longer glued to a letter, and would be a link.
		i := strings.IndexAny(after, ":.")
		after = after[:i] + `\` + after[i:]
	}
	return fmt.Sprintf("&#x%X;", r) + after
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
	before := text[:len(text)-size]
	if endsInEscape(before) {
		before += `\` // the backslash would escape the "&"
	} else if word, ok := strings.CutSuffix(before, "_"); ok && !endsInEscape(word) {
		before = word + `\_` // it is no longer inside a word
	}
	return before + fmt.Sprintf("&#x%X;", r)
}

// blocksMarker reports whether an emphasis marker has no effect between outside
// and the character on its inner side.
func blocksMarker(outside rune, marker string, inside rune) bool {
	if !strings.ContainsAny(marker, "*_~") || outside == utf8.RuneError || unicode.IsSpace(outside) || isPunct(outside) {
		return false
	}
	return marker == "_" || isPunct(inside)
}

// oneLine joins the lines of s with spaces.
func oneLine(s string) string {
	return strings.ReplaceAll(unixLines.Replace(s), "\n", " ")
}

// codeSpan wraps value in enough backticks that none inside close it early.
func codeSpan(value string) string {
	value = dropBlankLines(value)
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
	if longest >= 2 {
		// At the start of a line, three backticks could open a code block.
		value = strings.ReplaceAll(value, "\n", " ")
	}
	ticks := strings.Repeat("`", longest+1)
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") ||
		(len(value) > 1 && value[0] == ' ' && value[len(value)-1] == ' ' && strings.TrimSpace(value) != "") {
		value = " " + value + " "
	}
	return ticks + value + ticks
}

// text escapes s as escapeText does, for where the writer is.
func (w *Writer) text(s string, lineStart, strikes bool) string {
	if w.oneLine {
		return escapeText(oneLine(s), false, strikes)
	}
	return escapeText(s, lineStart, strikes)
}

// escapeText escapes the characters of a text node that Markdown would
// otherwise read as markup. lineStart is whether the text starts a line,
// and strikes whether two "~" could pair up.
func escapeText(s string, lineStart, strikes bool) string {
	s = unixLines.Replace(s)
	if lineStart {
		s = strings.TrimLeft(s, " \t\n") // a blank line would end a paragraph or list item
	}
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

// unixLines ends lines with "\n" only. Markdown takes a "\r" for a line end too.
var unixLines = strings.NewReplacer("\r\n", "\n", "\r", "\n")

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
	last := len([]rune(strings.TrimRightFunc(s, unicode.IsSpace))) - 1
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
			escape = isASCIIPunct(after) || i == last // a marker may follow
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
// its own address, and whether n is one. GitHub decodes the character
// references in it, so an address with one is not.
func autolink(n *Link) (string, bool) {
	if n.Title != "" || len(n.Children) != 1 || reference.MatchString(n.URL) {
		return "", false
	}
	label, ok := n.Children[0].(*Text)
	if !ok {
		return "", false
	}
	return label.Value, label.Value == n.URL && uriAutolink.MatchString(n.URL) ||
		"mailto:"+label.Value == n.URL && emailAutolink.MatchString(label.Value)
}

// The addresses CommonMark allows in an autolink, and a character reference.
var (
	uriAutolink   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]{1,31}:[^\x00-\x20\x7f<>]*$`)
	reference     = regexp.MustCompile(`&#?[0-9A-Za-z]+;`)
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
	return ` "` + escapeQuoted(dropBlankLines(t), `"`) + `"`
}

// dropBlankLines removes the blank lines from s, which would end the paragraph
// it is in.
func dropBlankLines(s string) string { return blankLines.ReplaceAllString(s, "\n") }

var blankLines = regexp.MustCompile(`\n\s*\n`)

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
