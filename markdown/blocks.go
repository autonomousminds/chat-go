package markdown

import (
	"regexp"
	"slices"
	"strings"

	"github.com/yuin/goldmark/text"
)

// A blockScanner reads a document line by line and knows where its last block
// starts, by the rules of CommonMark: https://spec.commonmark.org/0.31.2.
// The zero value is at the start of a document.
type blockScanner struct {
	pos int // the end of the lines read
	// start is where the inline text of the last block begins.
	start int
	// para is whether that block is a paragraph the next line may go on with.
	para bool
	// table is whether the lines of that paragraph are the rows of a table.
	table bool
	// header is the last line of the paragraph, which a table could start with.
	header string
	// ruled is whether the paragraph has a row of dashes that did not make a
	// table. Then no other does.
	ruled bool
	// containers holds the block quotes and list items around it, the outer
	// ones first.
	containers []container
	// fence is the code fence the last line is in, if any.
	fence openFence
	// underline is where the last line begins if it makes the paragraph
	// before it a heading, or else 0.
	underline int
	// unclear is where the last line begins if it may go on with the paragraph
	// before it as well as start a block, or else 0.
	unclear int
}

// A container is a block quote or a list item.
type container struct {
	quote bool
	width int  // how far a list item indents its text
	empty bool // whether nothing followed the marker of a list item yet
}

// clone returns a copy of b to read other lines with.
func (b *blockScanner) clone() blockScanner {
	c := *b
	c.containers = slices.Clone(b.containers)
	return c
}

// scan reads the next line, with its line break. partial is whether more of the
// line may come; then it must be the last one. scan reports whether the line
// belongs to a fenced code block.
func (b *blockScanner) scan(line string, partial bool) (fenced bool) {
	begin := b.pos
	b.pos += len(line)
	b.underline, b.unclear = 0, 0

	c := newCursor(line)
	inside := b.match(&c, true)
	matched := inside == len(b.containers)
	if b.fence.marker != "" {
		if matched {
			b.fence.text, b.start = b.pos, b.pos
			if !strings.HasSuffix(line, "\n") {
				b.fence.text = begin + c.pos
			}
			if c.indentation() < 4 && b.fence.closedBy(c.rest()) {
				b.fence = openFence{}
			}
			return true
		}
		b.fence, b.para = openFence{}, false
	}
	if b.para && !b.table && b.start < begin {
		// The line above can be a heading or the header row of a table.
		if matched && c.indentation() < 4 && isUnderline(c.rest()) {
			b.underline, b.para = begin, false
			return false
		}
		if b.startsTable(&c) {
			b.start, b.table = b.pos, true
			return false
		}
	}
	if b.para && partial && saysNothing(line) {
		b.unclear = begin
		return false
	}
	para := b.para // whether the line may still go on with the paragraph
	for b.enter(&c, inside, para && matched) {
		inside, para = len(b.containers), false
	}
	b.scanText(&c, begin, inside, para, partial)
	return b.fence.marker != ""
}

// startsTable reports whether the line at c is the row of dashes that makes the
// line above it the header of a table.
func (b *blockScanner) startsTable(c *cursor) bool {
	row := c.rest()
	if b.ruled || !tableRule.MatchString(row) || listMarkerLen(row) > 0 {
		return false
	}
	b.ruled = cellCount(row) != cellCount(b.header)
	return !b.ruled && c.indentation() < 4 && dashedCells.MatchString(row)
}

// match moves c over the marks of the open containers, and returns how many of
// them its line is in. blank is whether a blank line goes on with a list item.
func (b *blockScanner) match(c *cursor, blank bool) int {
	for i := range b.containers {
		o := &b.containers[i]
		switch {
		case o.quote:
			if c.indentation() >= 4 || !strings.HasPrefix(c.rest(), ">") {
				return i
			}
			c.skipQuote()
		case blank && c.rest() == "":
			if o.empty {
				return i
			}
		case c.indentation() < o.width:
			return i
		default:
			o.empty = false
			c.column += o.width
		}
	}
	return len(b.containers)
}

// enter opens the container that starts at c, if any, in the first inside
// ones. interrupts is whether it would do so in the middle of a paragraph.
func (b *blockScanner) enter(c *cursor, inside int, interrupts bool) bool {
	rest := c.rest()
	if c.indentation() >= 4 || rest == "" || isRuleLine(rest) {
		return false
	}
	if rest[0] == '>' {
		c.skipQuote()
		b.containers = append(b.containers[:inside], container{quote: true})
		return true
	}
	n := listMarkerLen(rest)
	if n == 0 {
		return false
	}
	if number := strings.TrimLeft(rest[:n-1], "0"); interrupts &&
		(n == len(rest) || isASCIIDigit(rest[0]) && number != "1") {
		return false // it goes on with the paragraph
	}
	item := container{width: c.indentation() + n}
	c.skip(n)
	switch padding := c.indentation(); {
	case c.rest() == "":
		item.empty = true
		item.width++
	case padding > 4: // the item starts with indented code
		item.width++
		c.column++
	default:
		item.width += padding
		c.column += padding
	}
	b.containers = append(b.containers[:inside], item)
	return true
}

// scanText reads what follows the containers of a line that begins at begin and
// is in the first inside of the open ones.
func (b *blockScanner) scanText(c *cursor, begin, inside int, para, partial bool) {
	text, at := c.rest(), begin+c.pos
	indented := c.indentation() >= 4
	starts := b.pos // where the inline text of a new block starts
	switch {
	case text == "", indented && !para:
	case indented:
		b.goOn(text, begin, at)
		return
	case isRuleLine(text) && (!partial || text[0] == '-'):
	case isHeadingLine(text):
		starts = at
	default:
		marker := fenceMarker(text)
		if marker == "" && !para {
			b.containers = b.containers[:inside]
			b.start, b.para, b.table, b.ruled = at, true, false, false
			if partial && text[0] == '|' {
				b.start += lastCell(text) // more likely a table than a paragraph
				return
			}
		}
		if marker == "" {
			b.goOn(text, begin, at) // it may lack the marks of the containers
			return
		}
		b.fence = openFence{marker: marker, prefix: blankMarkers(c.line[:c.pos]), text: b.pos}
	}
	b.containers = b.containers[:inside]
	b.start, b.para, b.table = starts, false, false
}

// goOn reads text, which begins at offset at of the line at begin, as a line of
// the last paragraph.
func (b *blockScanner) goOn(text string, begin, at int) {
	b.header = text
	switch {
	case b.table:
		b.start = at + lastCell(text)
	case b.start >= begin && linkDefinition.MatchString(text):
		b.start = b.pos // it is not part of the paragraph's text
	}
}

// holds reports whether line, of which more may come, is certain to be in the
// open code fence.
func (b *blockScanner) holds(line string) bool {
	if b.fence.marker == "" {
		return false
	}
	c, containers := newCursor(line), b.clone()
	return containers.match(&c, false) == len(b.containers)
}

// A cursor goes through the columns of a line. A tab reaches to the next
// multiple of four, and may be used in part.
type cursor struct {
	line   string // without white space at its end
	column int    // where the cursor is
	pos    int    // the offset of the first character from there on
	next   int    // the column of that character
}

func newCursor(line string) cursor {
	c := cursor{line: line}
	c.skip(0)
	c.line = strings.TrimRight(line, " \t\r\n")
	return c
}

// rest returns the line from the first character on.
func (c *cursor) rest() string {
	if c.pos >= len(c.line) {
		return ""
	}
	return c.line[c.pos:]
}

// indentation returns how many columns are before the first character.
func (c *cursor) indentation() int { return c.next - c.column }

// skip moves the cursor behind the next n characters.
func (c *cursor) skip(n int) {
	c.pos += n
	c.next += n
	c.column = c.next
	for c.pos < len(c.line) && (c.line[c.pos] == ' ' || c.line[c.pos] == '\t') {
		c.next++
		if c.line[c.pos] == '\t' {
			c.next = (c.next + 3) / 4 * 4
		}
		c.pos++
	}
}

// skipQuote moves the cursor behind a ">" and the space that belongs to it.
func (c *cursor) skipQuote() {
	c.skip(1)
	c.column += min(1, c.indentation())
}

// listMarkerLen returns the length of the bullet or number that starts s, or
// 0 if there is none.
func listMarkerLen(s string) int {
	n := 0
	for n < len(s) && n < 9 && isASCIIDigit(s[n]) {
		n++
	}
	marks := "-*+"
	if n > 0 {
		marks = ".)"
	}
	if n == len(s) || !strings.Contains(marks, s[n:n+1]) {
		return 0
	}
	if n++; n < len(s) && !isSpace(s[n]) {
		return 0
	}
	return n
}

// isRuleLine reports whether text is a rule, such as "---" or "* * *".
func isRuleLine(text string) bool {
	if text == "" || !strings.ContainsRune("*-_", rune(text[0])) {
		return false
	}
	return strings.Count(text, text[:1]) >= 3 && strings.Trim(text, text[:1]+" \t") == ""
}

// isUnderline reports whether text makes the paragraph above it a heading.
func isUnderline(text string) bool {
	return text != "" && (text[0] == '-' || text[0] == '=') && runLen(text, 0) == len(text)
}

// isHeadingLine reports whether text is a heading that starts with "#".
func isHeadingLine(text string) bool {
	rest := strings.TrimLeft(text, "#")
	n := len(text) - len(rest)
	return 1 <= n && n <= 6 && (rest == "" || isSpace(rest[0]))
}

// lastCell returns where the last cell of a table row begins.
func lastCell(row string) int {
	for i := len(row) - 1; i >= 0; i-- {
		if row[i] == '|' && (i == 0 || row[i-1] != '\\') {
			return i + 1
		}
	}
	return 0
}

// cellCount returns the number of cells in a table row.
func cellCount(row string) int {
	return len(cells(text.NewSegment(0, len(row)), []byte(row)))
}

// dashedCells matches a row whose every cell is dashes, with or without colons
// around them.
var dashedCells = regexp.MustCompile(`^\|?[ \t]*:?-+:?[ \t]*(\|[ \t]*:?-+:?[ \t]*)*\|?$`)

// linkDefinition matches a line that gives the address of a [label], but not a
// footnote.
var linkDefinition = regexp.MustCompile(
	`^\[(?:[^\[\]\\^]|\\.)(?:[^\[\]\\]|\\.)*\]:[ \t]*(?:<[^<>]*>|[^\s<]\S*)` +
		`(?:[ \t]+(?:"[^"]*"|'[^']*'|\([^()]*\)))?$`)

// An openFence is an open code fence.
type openFence struct {
	marker string // the characters that opened it
	prefix string // what its closing line needs in front to stay in its containers
	text   int    // where the text of a last line without a line break starts, or its end
}

// fenceMarker returns the characters that open a code fence at the start of
// text, or "".
func fenceMarker(text string) string {
	if text[0] != '`' && text[0] != '~' {
		return ""
	}
	n := runLen(text, 0)
	if n < 3 || text[0] == '`' && strings.Contains(text[n:], "`") {
		return ""
	}
	return text[:n]
}

// blankMarkers returns lead, the marks of the containers around a line, as the
// next line repeats them.
func blankMarkers(lead string) string {
	return strings.Map(func(r rune) rune {
		if r == '>' || r == '\t' {
			return r
		}
		return ' '
	}, lead)
}

// closedBy reports whether text, the text of a line, closes f.
func (f openFence) closedBy(text string) bool {
	return len(text) >= len(f.marker) && strings.Trim(text, f.marker[:1]) == ""
}

// close returns s, which ends inside f, with f closed. If s is partial, a last
// line that could be the start of the closing fence is left out.
func (f openFence) close(s string, partial bool) string {
	last := strings.Trim(s[f.text:], " \t\r\n")
	if partial && last != "" && len(last) < len(f.marker) && strings.Trim(last, f.marker[:1]) == "" {
		s = s[:strings.LastIndexByte(s, '\n')+1] // the closing fence is arriving
	}
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + f.prefix + f.marker
}
