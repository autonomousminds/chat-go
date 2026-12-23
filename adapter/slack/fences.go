package slack

import (
	"regexp"
	"slices"
	"strings"
)

// Code blocks and tables are followed line by line here, so that a reply can be
// cut between messages and each part still shows them.

// fenceTracker follows fenced code blocks line by line wherever they are, also
// in list items and quotes, to tell code from prose.
type fenceTracker struct {
	open *openFence // the code block that has not been closed, or nil

	// quotes is how many block quotes the last line of prose is in, and items
	// are the columns at which the text of the list items around it starts,
	// counted from the innermost quote.
	quotes int
	items  []int
}

// holds reports whether line, the next one, is code or a fence.
func (t *fenceTracker) holds(line string) bool {
	if t.open != nil {
		if _, ok := t.open.inside(line); ok {
			return true
		}
	}
	return t.after(line).open != nil
}

// feed takes one complete line, without its newline.
func (t *fenceTracker) feed(line string) { *t = t.after(line) }

// after returns the tracker for what follows line.
func (t *fenceTracker) after(line string) fenceTracker {
	next := *t
	if t.open != nil {
		if text, ok := t.open.inside(line); ok {
			if t.open.closedBy(text) {
				next.open = nil
			}
			return next
		}
		next.open = nil
	}
	if strings.TrimSpace(line) == "" {
		return next
	}
	line = expandTabs(line)
	containers := containerPattern.FindString(line)
	quotes := strings.Count(containers, ">")
	lists := containers[strings.LastIndexByte(containers, '>')+1:]
	if quotes > 0 {
		lists = strings.TrimPrefix(lists, " ")
	}
	if quotes != t.quotes {
		next.quotes, next.items = quotes, nil
	}
	// The line is in the items whose text starts no further right, and in
	// those it starts itself.
	indent := indentation(lists)
	next.items = slices.DeleteFunc(slices.Clone(next.items), func(column int) bool { return column > indent })
	text := line[len(containers)-len(lists):]
	for _, item := range itemPattern.FindAllStringIndex(lists, -1) {
		if breakPattern.MatchString(text[item[0]:]) {
			break // a horizontal rule such as "- - -" starts no items
		}
		next.items = append(next.items, item[1])
	}

	m := fencePattern.FindStringSubmatch(line[len(containers):])
	if m == nil || m[1][0] == '`' && strings.Contains(m[2], "`") {
		return next // a backtick fence's info string has no backticks
	}
	next.open = &openFence{
		marker: m[1],
		info:   strings.TrimRight(m[2], " \t\r"),
		quotes: quotes,
		indent: strings.Map(func(r rune) rune {
			if r == '>' {
				return r
			}
			return ' '
		}, containers),
	}
	if n := len(next.items); n > 0 {
		next.open.items, next.open.column = next.items, next.items[n-1]
	}
	next.open.maxIndent = max(3, len(lists)-next.open.column)
	if len(next.open.closing()) > maxFence {
		next.open = nil
	}
	return next
}

// maxFence is the longest line that closes a code block. A longer one leaves
// no room for text in the messages that a block is split over, where it stands
// at both ends, so what it opens is not treated as code.
const maxFence = 1000

// startMessage returns text, which comes after a line break outside code, as
// the start of a message. Without the list around it, a line indented by four
// columns or more would be code, so then it starts a list item of its own.
func (t *fenceTracker) startMessage(text string) string {
	first, _, _ := strings.Cut(text, "\n")
	line := expandTabs(first)
	indent := indentation(line)
	if t.quotes > 0 || indent <= maxBlockIndent || indent == len(line) {
		return text
	}
	for _, column := range slices.Backward(t.items) {
		if column <= indent {
			if indent-column > maxBlockIndent {
				break // code after all
			}
			return itemIndent(indent, t.items) + line[indent:] + text[len(first):]
		}
	}
	return text
}

// openFence is a fenced code block that has not been closed.
type openFence struct {
	marker string // the fence run that opened it, such as "```"
	info   string // what follows the marker, such as the language
	// indent is what stands before the lines of the block, with list markers
	// as blanks, such as "> " or "   ".
	indent string
	quotes int   // the block quotes around it, with which it ends
	items  []int // the columns of the list items around it, as in fenceTracker
	column int   // the last of items, or 0
	// maxIndent is how far from column a closing fence may be: further right
	// it is code.
	maxIndent int
}

// inside returns line without the markers of the quotes around f and with the
// tabs of its indentation as blanks, and whether line is still in the quotes
// and in the list item around f.
func (f *openFence) inside(line string) (string, bool) {
	line = expandTabs(line)
	for range f.quotes {
		rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), ">")
		if !ok {
			return "", false
		}
		line = strings.TrimPrefix(rest, " ")
	}
	if strings.TrimSpace(line) != "" && indentation(line) < f.column {
		return "", false
	}
	return line, true
}

// closedBy reports whether text, a line from inside, closes the block.
func (f *openFence) closedBy(text string) bool {
	run := strings.Trim(text, " \t\r")
	return indentation(text)-f.column <= f.maxIndent &&
		len(run) >= len(f.marker) && strings.Trim(run, f.marker[:1]) == ""
}

// endsBefore reports whether the block ends with or before line, which comes
// after a line break.
func (f *openFence) endsBefore(line string) bool {
	text, ok := f.inside(line)
	return !ok || f.closedBy(text)
}

// expandTabs returns line with the tabs before its text, and between the
// markers of quotes and list items there, as blanks up to the next multiple of
// four columns.
func expandTabs(line string) string {
	containers := containerPattern.FindString(line)
	if !strings.Contains(containers, "\t") {
		return line
	}
	var out strings.Builder
	for _, r := range containers {
		if r == '\t' {
			out.WriteString("    "[out.Len()%4:])
		} else {
			out.WriteRune(r)
		}
	}
	return out.String() + line[len(containers):]
}

// indentation returns how many blanks line starts with.
func indentation(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// closing returns the line that closes the block.
func (f *openFence) closing() string { return f.indent + f.marker }

// opening returns the line that opens the block again in a new message. The
// lines that follow keep their indentation.
func (f *openFence) opening() string { return f.reopenedIndent() + f.marker + f.info }

// reopenedIndent is what stands before the block's fence in a new message.
// Without its list, a fence indented by four columns or more would be a line
// of code, so then it starts a list item of its own.
func (f *openFence) reopenedIndent() string {
	i := strings.LastIndexByte(f.indent, '>') + 1
	quote, blanks := f.indent[:i], f.indent[i:]
	if quote != "" {
		if blanks == "" {
			return quote
		}
		quote, blanks = quote+" ", blanks[1:]
	}
	return quote + itemIndent(len(blanks), f.items)
}

// maxBlockIndent is how many blanks may stand before a block, such as a fence
// or a list marker. With more, the line is code.
const maxBlockIndent = 3

// itemIndent returns what indents a line by the given number of columns at the
// start of a message: blanks, or where so many blanks would make the line code,
// markers for the list items around it. items are the columns at which their
// text starts. Outer items are left out as long as the first marker can stand
// at its column.
func itemIndent(columns int, items []int) string {
	if columns <= maxBlockIndent {
		return strings.Repeat(" ", columns)
	}
	var out strings.Builder
	for i, column := range items {
		if column > columns || i+1 < len(items) && out.Len() == 0 && items[i+1] <= min(columns, maxBlockIndent+len("- ")) {
			continue
		}
		width := column - out.Len()
		before := max(0, min(width-len("- "), maxBlockIndent))
		out.WriteString(strings.Repeat(" ", before) + "-" + strings.Repeat(" ", width-before-len("-")))
	}
	return out.String() + strings.Repeat(" ", columns-out.Len())
}

// openFenceIn returns the code fence left open at the end of text, or nil.
func openFenceIn(text string) *openFence { return trackFences(text).open }

// trackFences returns the state at the end of text.
func trackFences(text string) fenceTracker {
	var t fenceTracker
	for line := range strings.Lines(text) {
		t.feed(strings.TrimSuffix(line, "\n"))
	}
	return t
}

// mapProse returns md with f applied to each run of lines outside fenced code
// blocks.
func mapProse(md string, f func(string) string) string {
	var out, prose strings.Builder
	flush := func() {
		if prose.Len() > 0 {
			out.WriteString(f(prose.String()))
			prose.Reset()
		}
	}
	var t fenceTracker
	for line := range strings.Lines(md) {
		bare := strings.TrimSuffix(line, "\n")
		if t.holds(bare) {
			flush()
			out.WriteString(line)
		} else {
			prose.WriteString(line)
		}
		t.feed(bare)
	}
	flush()
	return out.String()
}

// segmentCutIndex returns where to cut text between two messages: after
// its last paragraph break, or else after its last line break, or 0.
func segmentCutIndex(text string) int {
	if i := strings.LastIndex(text, "\n\n"); i >= 0 {
		return i + 2
	}
	return strings.LastIndexByte(text, '\n') + 1
}

// headerBefore returns where the line before cut starts if it is the header
// row of a table whose separator row comes next, as the two only make a table
// together. Otherwise it returns cut.
func headerBefore(text string, cut int) int {
	next, _, _ := strings.Cut(text[cut:], "\n")
	start := strings.LastIndexByte(strings.TrimSuffix(text[:cut], "\n"), '\n') + 1
	if tableSeparatorPattern.MatchString(strings.TrimSpace(next)) && tableRowPattern.MatchString(strings.TrimSpace(text[start:cut])) {
		return start
	}
	return cut
}

// tableContinuation returns the header and separator rows of the table
// text ends in, so rows in the next message still render as a table, or ""
// when text does not end in a table.
func tableContinuation(text string) string {
	if !strings.HasSuffix(text, "\n") {
		return ""
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	start := len(lines)
	for start > 0 && tableRowPattern.MatchString(strings.TrimSpace(lines[start-1])) {
		start--
	}
	rows := lines[start:]
	for i, row := range rows {
		if tableSeparatorPattern.MatchString(strings.TrimSpace(row)) {
			if i == 0 {
				return ""
			}
			return rows[i-1] + "\n" + row + "\n"
		}
	}
	return ""
}

var (
	containerPattern      = regexp.MustCompile("^(?:[ \t>]|(?:[-+*]|\\d{1,9}[.)])[ \t])*")
	itemPattern           = regexp.MustCompile("[^ \t]+[ \t]+")
	fencePattern          = regexp.MustCompile("^(`{3,}|~{3,})(.*)$")
	breakPattern          = regexp.MustCompile("^(?:(?:-[ \t]*){3,}|(?:\\*[ \t]*){3,})\r?$")
	tableRowPattern       = regexp.MustCompile(`^\|.*\|$`)
	tableSeparatorPattern = regexp.MustCompile(`^\|[\s:]*-+[\s:]*(\|[\s:]*-+[\s:]*)*\|$`)
)
