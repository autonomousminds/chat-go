package markdown

import (
	"regexp"
	"strings"
)

// A StreamRenderer turns Markdown that arrives in pieces, such as tokens from
// a language model, into text that is safe to show at every step: unclosed
// emphasis and code are closed, and a table is held back until its header
// separator arrives so its first row never flashes as plain text.
//
// Push and Committable take time proportional to the text pushed. Render and
// Finish copy the whole text so far, and read its last block again.
//
// The zero value is ready to use. A StreamRenderer is not safe for
// concurrent use.
type StreamRenderer struct {
	text     strings.Builder
	finished bool

	// Every offset is into text. Lines before line are complete.
	line int
	// blocks has read the complete lines. Emphasis, code and links cannot
	// reach back over the start of its last block.
	blocks blockScanner
	// inline has read the complete lines from inlineBlock, which is the start
	// of the last block at the time.
	inline      inlineScanner
	inlineBlock int
	// table is the state of the table rows that end the complete lines, and
	// held where they start.
	table tableState
	held  int
	// beforeHeld is what blocks was at held.
	beforeHeld blockScanner
	// committed is how much of the complete lines Committable returns.
	committed int
}

type tableState int

const (
	noTable tableState = iota
	// tableHeld is rows whose separator line has not arrived.
	tableHeld
	tableConfirmed
)

// Push appends a piece of Markdown.
func (r *StreamRenderer) Push(chunk string) {
	from := r.text.Len() // the text before chunk has no line break left to find
	r.text.WriteString(chunk)
	text := r.text.String()
	for {
		n := strings.IndexByte(text[from:], '\n')
		if n < 0 {
			break
		}
		from += n + 1
		r.scanLine(text[r.line:from])
		r.line = from
	}
	if strings.Contains(chunk, "\n") {
		r.commit()
	}
}

// Text returns everything pushed so far, unchanged.
func (r *StreamRenderer) Text() string { return r.text.String() }

// Render returns the Markdown to show now.
func (r *StreamRenderer) Render() string {
	text := r.text.String()
	line := text[r.line:]
	if !r.finished && !r.blocks.holds(line) {
		switch {
		case r.table == tableHeld:
			end := r.beforeHeld.clone()
			return heal(text[:r.held], &end, true)
		case r.table == noTable && strings.HasPrefix(strings.TrimLeft(line, " \t"), "|"):
			text, line = text[:r.line], "" // the header row is arriving
		}
	}
	end := r.blocks.clone()
	if line != "" {
		end.scan(line, !r.finished)
	}
	return heal(text, &end, !r.finished)
}

// Committable returns the Markdown that is safe to send to a platform that
// can only append to a message, such as a native streaming API. It is
// returned unhealed, and each result begins with the one before.
//
// It holds back what later text could still change the meaning of: the line
// being written, table rows whose separator line has not arrived, and
// emphasis, code or a link that has not been closed. Inside a code fence
// everything is literal, so nothing is held back there. After Finish it is
// everything pushed.
func (r *StreamRenderer) Committable() string {
	text := r.text.String()
	if r.finished || r.blocks.holds(text[r.line:]) {
		return text
	}
	return text[:r.committed]
}

// Finish marks the stream complete and returns the final Markdown.
func (r *StreamRenderer) Finish() string {
	r.finished = true
	return r.Render()
}

// scanLine takes in one complete line.
func (r *StreamRenderer) scanLine(line string) {
	text := strings.TrimSpace(line)
	if r.table == noTable && tableRow.MatchString(text) {
		r.beforeHeld = r.blocks.clone()
	}
	fenced := r.blocks.scan(line, false)
	switch {
	case fenced:
		r.table = noTable
	case tableSeparator.MatchString(text):
		r.table = tableConfirmed
	case !tableRow.MatchString(text):
		r.table = noTable
	case r.table == noTable:
		r.table, r.held = tableHeld, r.line
	}
}

// commit updates committed after new complete lines.
func (r *StreamRenderer) commit() {
	limit := r.line
	if r.table == tableHeld {
		limit = r.held
	}
	text := r.text.String()
	start := r.blocks.start
	// Text that ends with its line, such as a heading, only waits if Finish
	// would close something in it.
	if start < limit && (r.blocks.para || closeInline(text[start:limit], false) != text[start:limit]) {
		if r.inlineBlock != start {
			r.inline, r.inlineBlock = inlineScanner{}, start
		}
		r.inline.scan(text[start:limit])
		if open := r.inline.firstOpen(); open >= 0 {
			limit = start + open
		}
	}
	// A line that starts a new block can only release text, never take
	// back what was sent.
	r.committed = max(r.committed, limit)
}

// codeSpanEnd returns the offset in text just past the backtick run that
// closes a code span opened with run, or -1.
func codeSpanEnd(text, run string) int {
	for i := 0; i < len(text); {
		n := strings.IndexByte(text[i:], '`')
		if n < 0 {
			return -1
		}
		i += n
		closing := leadingRun(text[i:])
		i += len(closing)
		if closing == run {
			return i
		}
	}
	return -1
}

// leadingRun returns the run of equal bytes that s starts with.
func leadingRun(s string) string {
	n := 0
	for n < len(s) && s[n] == s[0] {
		n++
	}
	return s[:n]
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

var (
	tableRow       = regexp.MustCompile(`^\|.*\|$`)
	tableSeparator = regexp.MustCompile(`^\|[\s:]*-+[\s:]*(\|[\s:]*-+[\s:]*)*\|$`)
)
