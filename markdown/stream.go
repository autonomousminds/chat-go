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
	// block is where the inline content that is still open to change starts:
	// emphasis, code and links cannot reach back over it.
	block int
	// quotes is how many block quotes are around the text at block.
	quotes int
	// items is the list items around the last complete line.
	items itemColumns
	// inline has read the complete lines from inlineBlock, which is block at
	// the time.
	inline      inlineScanner
	inlineBlock int
	// fence is the open code fence, if any.
	fence openFence
	// table is the state of the table rows that end the complete lines, and
	// held where they start.
	table tableState
	held  int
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
		r.scanLine(text[r.line:from], from)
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
	if r.fence.marker != "" {
		if line := text[r.line:]; line == "" || r.fence.holds(line) {
			return r.fence.close(text, !r.finished)
		}
	}
	if r.finished {
		start := r.healFrom(text)
		return text[:start] + closeMarkers(text[start:], r.items)
	}
	switch {
	case r.table == tableHeld:
		text = text[:r.held]
	case r.table == noTable && strings.HasPrefix(strings.TrimLeft(text[r.line:], " \t"), "|"):
		text = text[:r.line] // the header row is arriving
	}
	start := r.healFrom(text)
	return text[:start] + heal(text[start:], true, r.items)
}

// healFrom returns where the part of text that may need healing starts.
// Everything before block is complete, except a heading right before the end:
// it has no more lines, but may lack a closing marker.
func (r *StreamRenderer) healFrom(text string) int {
	start := min(r.block, len(text))
	if start < len(text) || !strings.HasSuffix(text, "\n") {
		return start
	}
	last := strings.LastIndexByte(text[:len(text)-1], '\n') + 1
	line := text[last:]
	c := scanContainers(line)
	if isHeadingLine(strings.TrimSpace(line[c.width:])) && !c.indented(line, r.items) {
		return last
	}
	return start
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
	if line := text[r.line:]; r.finished || r.fence.marker != "" && r.fence.holds(line) && !r.fence.mayEnd(line) {
		return text
	}
	return text[:r.committed]
}

// Finish marks the stream complete and returns the final Markdown.
func (r *StreamRenderer) Finish() string {
	r.finished = true
	return r.Render()
}

// scanLine takes in one complete line, which ends at offset end.
func (r *StreamRenderer) scanLine(line string, end int) {
	t := strings.TrimSpace(line)
	if r.fence.marker != "" && r.fence.holds(line) {
		if r.fence.closedBy(line) {
			r.fence = openFence{}
		}
		r.block = end
		return
	}
	r.fence = openFence{}
	para := r.block < r.line
	c := r.items.containers(line, para, r.quotes)
	r.items = r.items.next(line, c, para && c.quotes <= r.quotes)
	if fence, ok := fenceIn(line, c); ok {
		r.fence, r.block, r.table = fence, end, noTable
		return
	}
	switch {
	case tableSeparator.MatchString(t):
		r.table, r.block = tableConfirmed, end
		return
	case tableRow.MatchString(t):
		if r.table == noTable {
			r.table, r.held = tableHeld, r.line
		}
		r.block = end
		return
	}
	r.table = noTable
	switch text := strings.TrimSpace(line[c.width:]); {
	case text == "" || isHeadingLine(text) || c.code, c.indented(line, r.items) && !para,
		isRuleLine(text) && !c.indented(line, r.items):
		r.block, r.quotes = end, c.quotes
	case c.item || c.quotes > r.quotes:
		r.block, r.quotes = r.line, c.quotes
	}
}

// commit updates committed after new complete lines.
func (r *StreamRenderer) commit() {
	limit := r.line
	if r.table == tableHeld {
		limit = r.held
	}
	if r.block < limit {
		if r.inlineBlock != r.block {
			r.inline, r.inlineBlock = inlineScanner{}, r.block
		}
		r.inline.scan(r.text.String()[r.block:limit])
		if open := r.inline.firstOpen(); open >= 0 {
			limit = r.block + open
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
