package markdown

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Heal closes the Markdown constructs left open at the end of a partial
// document, so that it can be shown before the rest arrives: code fences,
// inline code, bold, italic and strikethrough. A link whose URL is not
// complete yet is shown as its label, and an incomplete image not at all.
//
// Only the end of the last block is touched, because inline Markdown does not
// reach from one block into the next.
func Heal(s string) string { return heal(s, true, nil) }

// closeMarkers is Heal for a document that is complete, or for the end of one
// that starts inside items. It closes code fences
// and emphasis, but keeps an unfinished link as it was written: no more of
// it will come, and dropping its URL would lose text.
func closeMarkers(s string, items itemColumns) string { return heal(s, false, items) }

func heal(s string, partial bool, items itemColumns) string {
	end := scanBlocks(s, partial, items)
	if end.fence.marker != "" {
		return end.fence.close(s, partial)
	}
	if end.stop > 0 {
		s = s[:end.stop]
	}
	head, tail := s[:end.start], s[end.start:]
	above := tail[:strings.LastIndexByte(tail, '\n')+1]
	if partial {
		if isRule(tail[len(above):]) {
			// More often the start of bold italic text than a rule.
			return head + above
		}
		tail = closeLinks(tail)
	}
	var underline string
	// An unfinished link may have taken the line with it.
	if end.underline && strings.HasPrefix(tail, above) {
		line := len(above) - 1
		tail, underline = tail[:line], tail[line:]
	}
	tail = closeInline(tail, partial)
	if partial && underline != "" {
		// A paragraph followed by "-" would show as a heading for as long as
		// it takes the rest of the list item to arrive. A zero-width space
		// makes the line text.
		underline = strings.TrimRight(underline, " \t") + "\u200b"
	}
	if strings.TrimSpace(tail) == "" && end.start < len(s) && startsUnderline(head[strings.LastIndexByte(head, '\n')+1:]) {
		// So would an item that starts with a link of which nothing can be
		// shown yet.
		tail = "\u200b"
	}
	return head + tail + underline
}

// blockEnd describes where a partial document stops.
type blockEnd struct {
	start     int       // where the inline text of the last block begins
	fence     openFence // the open code fence, if any
	underline bool      // the last line could turn the paragraph into a heading
	// stop is where the last line begins if it may go on with the paragraph
	// before it as well as start a block, or else 0.
	stop int
}

// scanBlocks finds the last block of s, of which more may come if partial.
// s starts inside items.
func scanBlocks(s string, partial bool, items itemColumns) blockEnd {
	var (
		end    blockEnd
		quotes int  // block quotes around the last line
		para   bool // whether the last line is paragraph text
	)
	for pos := 0; pos < len(s); {
		next := len(s)
		if i := strings.IndexByte(s[pos:], '\n'); i >= 0 {
			next = pos + i + 1
		}
		line := s[pos:next]
		c := items.containers(line, para, quotes)
		text := strings.TrimRight(line[c.width:], " \t\r\n")

		if end.fence.marker != "" && end.fence.holds(line) {
			if end.fence.closedBy(line) {
				end.fence, para = openFence{}, false
				end.start = next
			}
			pos = next
			continue
		}
		end.fence = openFence{}
		if f, ok := fenceIn(line, c); ok {
			end.fence = f
			items = items.next(line, c, false)
			pos = next
			continue
		}

		cutOff := !strings.HasSuffix(line, "\n")
		sameItem := c.quotes == quotes && indentation(line) >= items.around(c.quotes, maxColumn)
		end.underline = cutOff && para && sameItem && startsUnderline(line)
		if !end.underline {
			items = items.next(line, c, para && c.quotes <= quotes)
		}
		switch {
		case end.underline:
		case partial && cutOff && para && saysNothing(line):
			end.stop = pos
		case !(partial && cutOff) && !c.indented(line, items) &&
			(isRuleLine(text) || para && !cutOff && sameItem && isUnderline(text)):
			end.start, para = next, false
		case text == "", c.code, !para && c.indented(line, items):
			end.start, para = next, false
		case isHeadingLine(text):
			end.start, para = pos+c.width, false
		case text[0] == '|':
			end.start, para = pos+c.width+lastCell(text), false
		case !para || c.item || c.quotes > quotes:
			end.start, para = pos+c.width, true
		default:
			// A paragraph goes on without the marks of the quotes it is in.
			pos = next
			continue
		}
		quotes = c.quotes
		pos = next
	}
	return end
}

// containers is what stands before the text of a line.
type containers struct {
	width  int  // in bytes
	quotes int  // the number of block quotes
	item   bool // whether the line starts a list item
	code   bool // whether that item starts with indented code
}

func scanContainers(line string) containers {
	var c containers
	col := 0         // the column at c.width
	skip := func() { // passes over white space
		n := len(line[c.width:]) - len(strings.TrimLeft(line[c.width:], " \t"))
		col = columnAfter(col, line[c.width:c.width+n])
		c.width += n
	}
	for skip(); ; skip() {
		rest := line[c.width:]
		if strings.HasPrefix(rest, ">") {
			c.width++
			c.quotes++
			col++
			continue
		}
		n := listMarkerLen(rest)
		if n == 0 {
			return c
		}
		c.width += n
		c.item = true
		col += n
		end := col
		if skip(); col > end+4 && strings.TrimSpace(line[c.width:]) != "" {
			c.code = true
			return c
		}
	}
}

// listMarkerLen returns the length of the bullet or number that starts s, or
// 0 if there is none.
func listMarkerLen(s string) int {
	n := 0
	for n < len(s) && n < 9 && '0' <= s[n] && s[n] <= '9' {
		n++
	}
	if n == len(s) {
		return 0
	}
	if marks := "-*+"; n > 0 {
		marks = ".)"
		if !strings.Contains(marks, s[n:n+1]) {
			return 0
		}
	} else if !strings.Contains(marks, s[:1]) {
		return 0
	}
	if n++; n < len(s) && !isSpace(s[n]) {
		return 0
	}
	return n
}

// startsUnderline reports whether line could be the start of a heading's
// underline as well as that of a list item or a rule.
func startsUnderline(line string) bool {
	switch strings.Trim(line, "> \t") {
	case "-", "--", "=", "==":
		return true
	}
	return false
}

// saysNothing reports whether line, of which more may come, is too short to
// tell what it is: blank so far, or characters that could begin a list item,
// a rule or a heading as well as emphasis or text.
func saysNothing(line string) bool {
	switch text := strings.TrimLeft(line, "> \t"); text {
	case "", "*", "+", "--", "---":
		return true
	default:
		return strings.Trim(text, "#") == ""
	}
}

// itemColumns holds the columns at which the text of the open list items
// starts, the outer items first. The first list is for the items outside of
// block quotes, the next for those inside one, and so on, each column counted
// as indentation does.
type itemColumns [][]int

const maxColumn = math.MaxInt

// around returns the column of the innermost item, inside the given number of
// quotes, that text at column col can belong to, or 0 if there is none.
func (items itemColumns) around(quotes, col int) int {
	if open := items.open(quotes, col); len(open) > 0 {
		return open[len(open)-1]
	}
	return 0
}

// open returns the columns of all items that text at column col can belong to.
func (items itemColumns) open(quotes, col int) []int {
	if quotes >= len(items) {
		return nil
	}
	cols := items[quotes]
	n := len(cols)
	for n > 0 && cols[n-1] > col {
		n--
	}
	return cols[:n:n]
}

// containers is scanContainers for a line that comes after these items. para is
// whether the line before is a paragraph inside the given number of quotes. A
// number other than 1 does not start a list in the middle of a paragraph.
func (items itemColumns) containers(line string, para bool, quotes int) containers {
	c := scanContainers(line)
	if !para || !c.item {
		return c
	}
	text := strings.TrimLeft(line, "> \t")
	number := text[:len(text)-len(strings.TrimLeft(text, "0123456789"))]
	lead := line[:len(line)-len(text)]
	if number == "" || strings.TrimLeft(number, "0") == "1" || strings.Count(lead, ">") != quotes ||
		indentation(line) < items.around(quotes, maxColumn) {
		return c
	}
	return containers{width: len(lead), quotes: quotes}
}

// next returns the columns after line, whose containers are c. para is whether
// line may go on with a paragraph. It leaves items as it is.
func (items itemColumns) next(line string, c containers, para bool) itemColumns {
	if !c.item {
		if para {
			return items
		}
		if strings.TrimSpace(line[c.width:]) == "" {
			return items[:min(len(items), c.quotes+1)] // the inner quotes end
		}
	}
	var out itemColumns
	for quotes, lead := range strings.Split(line[:c.width], ">") {
		if quotes > 0 {
			lead = strings.TrimPrefix(lead, " ")
		}
		at := len(lead) - len(strings.TrimLeft(lead, " \t"))
		col := columns(lead[:at])
		open := items.open(quotes, col)
		for at < len(lead) { // each marker starts an item
			n := listMarkerLen(lead[at:])
			marker, rest := lead[at:at+n], lead[at+n:]
			padding := rest[:len(rest)-len(strings.TrimLeft(rest, " \t"))]
			end := columnAfter(col, marker)
			if col = columnAfter(end, padding); col > end+4 {
				open = append(open, end+1) // the item starts with code
				break
			}
			open = append(open, col)
			at += n + len(padding)
		}
		out = append(out, open)
	}
	return out
}

// indented reports whether line is too far to the right for a rule or a
// heading: it is code, or goes on with a paragraph.
func (c containers) indented(line string, items itemColumns) bool {
	col := indentation(line)
	return c.code || !c.item && col-items.around(c.quotes, col) >= 4
}

// isRuleLine reports whether text, a line without the marks of its containers,
// is a rule.
func isRuleLine(text string) bool {
	return len(text) >= 3 && strings.ContainsRune("*-_", rune(text[0])) && runLen(text, 0) == len(text)
}

// isUnderline reports whether text makes the paragraph above it a heading.
func isUnderline(text string) bool {
	return text != "" && (text[0] == '-' || text[0] == '=') && runLen(text, 0) == len(text)
}

// isRule reports whether line holds only "*" or "_" and enough of them for a
// rule.
func isRule(line string) bool {
	line = strings.TrimSpace(line)
	return len(line) >= 3 && (line[0] == '*' || line[0] == '_') && runLen(line, 0) == len(line)
}

// indentation returns the column at which the text of line starts, counted
// from the marker of the innermost block quote.
func indentation(line string) int {
	lead := line[:len(line)-len(strings.TrimLeft(line, "> \t"))]
	if i := strings.LastIndexByte(lead, '>'); i >= 0 {
		lead = strings.TrimPrefix(lead[i+1:], " ")
	}
	return columns(lead)
}

// columns returns how wide s, the start of a line, is. A tab reaches to the
// next multiple of four.
func columns(s string) int { return columnAfter(0, s) }

// columnAfter returns the column behind s, which starts at column n.
func columnAfter(n int, s string) int {
	for i := range len(s) {
		if s[i] == '\t' {
			n += 4 - n%4
		} else {
			n++
		}
	}
	return n
}

func isHeadingLine(text string) bool {
	rest := strings.TrimLeft(text, "#")
	n := len(text) - len(rest)
	return 1 <= n && n <= 6 && (rest == "" || isSpace(rest[0]))
}

// lastCell returns where the last cell of a table row begins.
func lastCell(row string) int {
	for i := len(row) - 1; i > 0; i-- {
		if row[i] == '|' && row[i-1] != '\\' {
			return i + 1
		}
	}
	return 1
}

// An openFence is an open code fence.
type openFence struct {
	marker string // the characters that opened it
	prefix string // what its closing line needs in front to stay in its containers
	quotes int    // the block quotes around it
	column int    // how far the list item it starts indents its text
}

func fenceIn(line string, c containers) (openFence, bool) {
	text := line[c.width:]
	if c.code || text == "" || text[0] != '`' && text[0] != '~' {
		return openFence{}, false
	}
	n := runLen(text, 0)
	if n < 3 || text[0] == '`' && strings.Contains(text[n:], "`") {
		return openFence{}, false
	}
	prefix := strings.Map(func(r rune) rune {
		if r == '>' || r == '\t' {
			return r
		}
		return ' '
	}, line[:c.width])
	f := openFence{marker: text[:n], prefix: prefix, quotes: c.quotes}
	if c.item {
		f.column = columns(prefix) - columns(prefix[:strings.LastIndexByte(prefix, '>')+1])
	}
	return f, true
}

func (f openFence) closedBy(line string) bool {
	text, ok := f.inside(line)
	if !ok || len(text)-len(strings.TrimLeft(text, " ")) > len(f.prefix)+3 {
		return false // indented too far, so it is code
	}
	text = strings.Trim(text, " \t\r\n")
	return len(text) >= len(f.marker) && strings.Trim(text, f.marker[:1]) == ""
}

// holds reports whether line is still inside the block quotes and the list
// item around f.
func (f openFence) holds(line string) bool {
	text, ok := f.inside(line)
	if !ok || strings.TrimSpace(text) == "" {
		return ok
	}
	quotes, code := len(line)-len(text), len(line)-len(strings.TrimLeft(text, " \t"))
	return columns(line[:code])-columns(line[:quotes]) >= f.column
}

// mayEnd reports whether line, of which more may come, is still too short to
// tell whether it is inside the list item around f.
func (f openFence) mayEnd(line string) bool {
	text, _ := f.inside(line)
	return strings.TrimSpace(text) == "" && columns(line)-columns(line[:len(line)-len(text)]) < f.column
}

// inside returns line without the markers of the block quotes around f, and
// whether it has them all.
func (f openFence) inside(line string) (string, bool) {
	for range f.quotes {
		rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), ">")
		if !ok {
			return "", false
		}
		line = rest
	}
	return line, true
}

// close returns s, which ends inside f, with f closed. If s is partial, a last
// line that could be the start of the closing fence is left out.
func (f openFence) close(s string, partial bool) string {
	line := strings.LastIndexByte(s, '\n') + 1
	if f.closedBy(s[line:]) {
		return s
	}
	last, _ := f.inside(s[line:])
	last = strings.Trim(last, " \t")
	if partial && last != "" && len(last) < len(f.marker) && strings.Trim(last, f.marker[:1]) == "" {
		s = s[:line] // the closing fence is arriving
	}
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + f.prefix + f.marker
}

// closeLinks replaces a link that is cut off at the end of s with its label,
// and drops an image that is.
func closeLinks(s string) string {
	if !strings.Contains(s, "[") {
		return s
	}
	closing := matchBrackets(s)
	lastLine := strings.LastIndexByte(s, '\n') + 1
	var b strings.Builder
	for i := 0; i < len(s); {
		n := 1
		switch s[i] {
		case '\\':
			n = 2
		case '`':
			n = codeSpanLen(s, i)
		case ']':
			if closing[i] >= 0 {
				size, _ := destinationLen(s[i+1:])
				n += size
			}
		case '!', '[':
			open := i
			if s[i] == '!' {
				open++
			}
			if open == len(s) || s[open] != '[' {
				break
			}
			end := closing[open]
			if end < 0 && open < lastLine {
				break // a bracket that is just a bracket
			}
			if end < 0 && strings.EqualFold(s[i:], "[x") {
				return b.String() // may be a checkbox
			}
			if end >= 0 && !cutLink(s, open, end) {
				break
			}
			switch {
			case open > i:
				return b.String()
			case end >= 0:
				return b.String() + closeLinks(s[open+1:end])
			}
			i++
			continue
		}
		n = min(n, len(s)-i)
		b.WriteString(s[i : i+n])
		i += n
	}
	return b.String()
}

// cutLink reports whether the brackets at open and end hold the label of a link
// that the end of s cuts off.
func cutLink(s string, open, end int) bool {
	if notLabel.MatchString(s[open : end+1]) {
		return false
	}
	if end+1 == len(s) {
		return true // its URL may follow yet
	}
	_, cut := destinationLen(s[end+1:])
	return cut
}

// notLabel matches brackets that are a footnote's or a checked checkbox, not a
// link's.
var notLabel = regexp.MustCompile(`^\[(\^.*|[xX])\]$`)

// matchBrackets returns, for each bracket in s, the index of its partner, or
// -1 if it has none.
func matchBrackets(s string) []int {
	pairs := make([]int, len(s))
	for i := range pairs {
		pairs[i] = -1
	}
	var open []int
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '`':
			i += codeSpanLen(s, i) - 1
		case '[':
			open = append(open, i)
		case ']':
			if n := len(open); n > 0 {
				pairs[i], pairs[open[n-1]] = open[n-1], i
				open = open[:n-1]
			}
		}
	}
	return pairs
}

// destinationLen returns the length of the "(url)" that starts s, or 0 if
// there is none, and whether it is cut off by the end of s.
func destinationLen(s string) (n int, cut bool) {
	if !strings.HasPrefix(s, "(") {
		return 0, false
	}
	start := 0
	if strings.HasPrefix(s, "(<") {
		// Between "<" and ">" a URL may hold spaces and parentheses.
		end := strings.IndexAny(s[2:], ">\n")
		if end < 0 {
			return 0, true
		}
		if s[2+end] == '\n' {
			return 0, false
		}
		start = 2 + end + 1
	}
	depth := min(start, 1) // the "(" is behind start
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '(':
			if depth++; depth > maxParens {
				return 0, false
			}
		case ')':
			if depth--; depth == 0 {
				return i + 1, false
			}
		case ' ', '\t', '\n':
			title, cut := titleLen(s[i:])
			if title == 0 {
				return 0, cut
			}
			return i + title, false
		}
	}
	return 0, true
}

// titleLen returns the length of what may follow the URL of a link, white
// space and a title up to the closing ")", or 0 if s starts with something
// else, and whether it is cut off by the end of s.
func titleLen(s string) (n int, cut bool) {
	rest := strings.TrimLeft(s, " \t\n")
	if rest != "" && (rest[0] == '"' || rest[0] == '\'') {
		end := strings.IndexByte(rest[1:], rest[0])
		if end < 0 {
			return 0, len(rest) <= maxTitle
		}
		rest = strings.TrimLeft(rest[end+2:], " \t\n")
	}
	if rest == "" {
		return 0, true
	}
	if rest[0] != ')' {
		return 0, false
	}
	return len(s) - len(rest) + 1, false
}

// maxParens is how deep parentheses may nest in a URL. Like the limit in
// CommonMark's reference implementation, it keeps hostile text from taking
// quadratic time.
const maxParens = 32

// maxTitle is how much of a link's title may arrive before its end does. What
// is longer is not waited for: it would be read again with every line.
const maxTitle = 1024

// closeInline closes the emphasis, strikethrough and inline code that s leaves
// open. What s ends with that has no meaning yet, such as a "**" with nothing
// after it, would keep a closing marker from working: it is left out if s is
// partial, and moved after the closing markers if not.
func closeInline(s string, partial bool) string {
	text := strings.TrimRight(s, " \t\r\n")
	var in inlineScanner
	in.scan(text)
	closers := ""
	if in.inCode {
		closers = openCode(text[in.pos:])
	}
	body := text
	if closers == "" {
		if in.inCode {
			body = body[:in.pos]
		}
		body = trimLone(strings.TrimRight(body, " \t\r\n"))
		in = inlineScanner{}
		in.scan(body)
	}
	for m := in.open; m != nil; m = m.below {
		if m.literal || strings.Trim(body[m.end:], " \t\n*_~`") == "" {
			continue // nothing to close, or to emphasise
		}
		if m.char == '~' && strings.Contains(closers, "~") {
			continue // a "~~" closes the last one only
		}
		closers += strings.Repeat(string(m.char), m.n)
	}
	if closers == "" {
		return s
	}
	rest := s[len(text):]
	if !partial {
		return body + closers + text[len(body):] + rest
	}
	// A space after the text could be the first of a hard line break.
	if _, lines, broken := strings.Cut(rest, "\n"); broken {
		return body + closers + "\n" + lines
	}
	return body + closers
}

// trimLone returns s without the backslash or the markers at its end that
// have nothing after them.
func trimLone(s string) string {
	if n := len(s); n > 0 && s[n-1] == '\\' && !escapedAt(s, n-1) {
		s = strings.TrimRight(s[:n-1], " \t\r\n")
	}
	if text := strings.TrimRight(s, "*_~"); text == "" || isSpace(text[len(text)-1]) {
		s = strings.TrimRight(text, " \t\r\n")
	}
	return s
}

// An inlineScanner finds the inline markup that a text leaves open. It reads
// as CommonMark does: code, addresses and HTML tags are literal, and emphasis
// inside a link does not reach out of it.
//
// When the text has grown by whole lines, another scan goes on where the last
// one stopped. The zero value is ready for a new text.
type inlineScanner struct {
	pos      int       // what is before it need not be read again
	open     *marker   // the last emphasis or strikethrough
	brackets []bracket // that have no partner
	// inCode is whether a code span without an end starts at pos, and
	// searched how far its end was looked for.
	inCode   bool
	searched int
}

// A bracket is a "[" that could start a link.
type bracket struct {
	at    int
	image bool
	open  *marker // the last marker that was open before it
}

// scan reads s from where the last scan stopped.
func (in *inlineScanner) scan(s string) {
	for in.pos < len(s) {
		i, n := in.pos, 1
		switch s[i] {
		case '\\':
			n = 2
		case '`':
			if n = in.codeSpan(s); n == 0 {
				return // the rest is code, so far
			}
		case '<':
			n = max(n, len(tagOrAutolink.FindString(s[i:])))
		case '[':
			if len(in.brackets) < maxBlockLinks {
				in.brackets = append(in.brackets, bracket{i, i > 0 && s[i-1] == '!', in.open})
			}
		case ']':
			if n = in.closeBracket(s); n == 0 {
				return // the rest is a URL, so far
			}
		case '*', '_', '~':
			n = runLen(s, i)
			in.open = delimit(in.open, s, i, n)
		case 'h', 'H', 'w', 'W':
			// Underscores and asterisks are part of an address.
			if startsURL(s[i:]) && (i == 0 || !isWordRune(rune(s[i-1]))) {
				n = max(n, bareURL(s[i:]))
			}
		}
		in.pos += n
	}
}

// firstOpen returns the offset of the first markup left open, or -1.
func (in *inlineScanner) firstOpen() int {
	first := -1
	if in.inCode {
		first = in.pos
	}
	if in.open != nil && in.open.first >= 0 && (first < 0 || in.open.first < first) {
		first = in.open.first
	}
	if len(in.brackets) > 0 && (first < 0 || in.brackets[0].at < first) {
		first = in.brackets[0].at
	}
	return first
}

// codeSpan returns the length of the code span that starts at in.pos, or 0
// if its end has not arrived.
func (in *inlineScanner) codeSpan(s string) int {
	run := leadingRun(s[in.pos:])
	if !in.inCode {
		in.inCode, in.searched = true, in.pos+len(run)
	}
	n := codeSpanEnd(s[in.searched:], run)
	if n < 0 {
		in.searched = len(s)
		return 0
	}
	in.inCode = false
	return in.searched + n - in.pos
}

// closeBracket handles the "]" at in.pos. It returns its length, with that of
// the "(url)" after it if they end a link, or 0 if the URL is cut off.
func (in *inlineScanner) closeBracket(s string) int {
	last := len(in.brackets) - 1
	if last < 0 {
		return 1
	}
	n, cut := destinationLen(s[in.pos+1:])
	if cut {
		return 0
	}
	b := in.brackets[last]
	in.brackets = in.brackets[:last]
	if n == 0 {
		return 1
	}
	in.open = b.open // what is in the label neither opens nor closes anything outside it
	if !b.image {
		// A link cannot hold another, so what is open around it is text.
		in.brackets = slices.DeleteFunc(in.brackets, func(b bracket) bool { return !b.image })
	}
	return 1 + n
}

// tagOrAutolink matches the HTML tag, or the address between "<" and ">",
// that a text starts with. It does not follow a tag into the next line, which
// may not have arrived.
var tagOrAutolink = regexp.MustCompile(`^<(?:[A-Za-z][A-Za-z0-9+.-]{1,31}:[^\s<>]*|/?[A-Za-z][A-Za-z0-9-]*(?:[ \t]+[A-Za-z_:][\w:.-]*(?:[ \t]*=[ \t]*(?:"[^"\n]*"|'[^'\n]*'|[^\s"'=<>` + "`" + `]+))?)*[ \t]*/?)>`)

// openCode returns what closes the inline code that starts s, if it is open.
func openCode(s string) string {
	n := runLen(s, 0)
	if strings.Trim(s, " \t\n*_~`") == "" {
		return ""
	}
	have := 0 // of the closing run
	for have < len(s) && s[len(s)-1-have] == '`' {
		have++
	}
	if have >= n {
		return ""
	}
	return strings.Repeat("`", n-have)
}

// A marker is a run of emphasis characters that has not been closed. It is
// never changed, so a bracket can keep the markers that were open before it.
type marker struct {
	char  byte
	n     int     // the characters not used yet
	at    int     // where the run begins
	end   int     // where the text after it begins
	below *marker // the one open before it, if any
	first int     // where the first open marker begins, or -1
	count int     // how many are on the stack, with this one
	// literal marks a run that was meant to open but cannot, as the first one
	// of "a**(b)**c". It is kept so that its partner is not taken for an
	// opening marker.
	literal bool
	// closes is whether the run could have closed emphasis too.
	closes bool
}

// push returns m on top of the markers in open.
func (m marker) push(open *marker) *marker {
	m.below, m.first, m.count = open, -1, 1
	if open != nil {
		m.first, m.count = open.first, open.count+1
	}
	if m.first < 0 && !m.literal {
		m.first = m.at
	}
	return &m
}

// delimit handles the run of n emphasis characters at s[i], following
// CommonMark: it closes markers in open, or is added to them.
func delimit(open *marker, s string, i, n int) *marker {
	r := flank(s, i, n)
	unused := n
	for m := open; m != nil && r.canClose && n > 0; m = m.below {
		if m.char != r.char || m.literal || !pairs(m, unused, r.canOpen, i+unused == len(s)) {
			continue
		}
		used := min(m.n, n)
		n -= used
		open = m.below
		if m.n > used {
			rest := *m
			rest.n -= used
			open = &rest
		}
	}
	// What follows an opening marker directly is not the end of anything.
	if n == unused && (open == nil || open.end != i) {
		if m := r.failedPartner(open, n); m != nil {
			return m.below
		}
	}
	literal := r.literal(n)
	switch {
	case !r.canOpen && !literal || n == 0 || open != nil && open.count == maxBlockEmphasis:
	case r.char == '~' && n != 2:
	default:
		open = marker{char: r.char, n: n, at: i, end: i + runLen(s, i), literal: literal, closes: r.canClose}.push(open)
	}
	return open
}

// A flanking is what the characters around a run of emphasis characters say
// about it.
type flanking struct {
	char          byte
	before, after rune // white space at the ends of the text
	// left is whether the run stands at the start of a word, and right whether
	// at the end of one, by CommonMark's rules.
	left, right       bool
	canOpen, canClose bool
}

// flank looks at the run of n emphasis characters at s[i].
func flank(s string, i, n int) flanking {
	f := flanking{char: s[i], before: ' ', after: ' '}
	if i > 0 {
		f.before, _ = utf8.DecodeLastRuneInString(s[:i])
	}
	if i+n < len(s) {
		f.after, _ = utf8.DecodeRuneInString(s[i+n:])
	}
	f.left = !unicode.IsSpace(f.after) && (!isPunct(f.after) || unicode.IsSpace(f.before) || isPunct(f.before))
	f.right = !unicode.IsSpace(f.before) && (!isPunct(f.before) || unicode.IsSpace(f.after) || isPunct(f.after))
	f.canOpen, f.canClose = f.left, f.right
	if f.char == '_' {
		f.canOpen = f.left && (!f.right || isPunct(f.before))
		f.canClose = f.right && (!f.left || isPunct(f.after))
	}
	return f
}

// failedPartner returns the marker in open that a run of n characters was
// meant to close, when either of them cannot be emphasis by the rules, as in
// "**a:**b" and "a**(b)**". Both are then text. It returns nil if there is none.
func (f flanking) failedPartner(open *marker, n int) *marker {
	if unicode.IsSpace(f.before) || unicode.In(f.before, unicode.Ps, unicode.Pi) {
		return nil // the run does not look like the end of an emphasis
	}
	for m := open; m != nil; m = m.below {
		if m.char == f.char && m.end-m.at == n && (m.literal && f.canClose || !f.right) {
			return m
		}
	}
	return nil
}

// literal reports whether a run, of which n characters are not used, was meant
// to open emphasis but cannot, or is a multiplication sign.
func (f flanking) literal(n int) bool {
	if f.char == '*' && n == 1 && isWordRune(f.before) && isWordRune(f.after) {
		return true
	}
	return f.right && !f.left && !unicode.IsSpace(f.after)
}

// pairs reports whether a run of n characters may close m. atEnd is whether
// the run ends the text, so that more of it may come, and opens whether it
// could open emphasis too.
func pairs(m *marker, n int, opens, atEnd bool) bool {
	size := m.end - m.at
	if m.char == '~' {
		return size == n || atEnd
	}
	// CommonMark's rule for a run that could be either: "*(**" is two starts.
	return !m.closes && !opens || (size+n)%3 != 0 || size%3 == 0
}

// codeSpanLen returns the length of the inline code that starts at s[i]. Code
// that is not closed takes the rest of s.
func codeSpanLen(s string, i int) int {
	run := leadingRun(s[i:])
	if n := codeSpanEnd(s[i+len(run):], run); n >= 0 {
		return len(run) + n
	}
	return len(s) - i
}

// runLen returns how often the byte at s[i] is repeated from there.
func runLen(s string, i int) int { return len(leadingRun(s[i:])) }
