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
// Its work is proportional to the text pushed, not to how often the text so
// far is asked for.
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
		return text[:r.block] + closeMarkers(text[r.block:])
	}
	if r.table == tableHeld {
		text = text[:r.held]
	}
	// Everything before block is complete, so only the rest needs healing.
	block := min(r.block, len(text))
	return text[:block] + Heal(text[block:])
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
	if r.finished || r.fence.marker != "" && r.fence.holds(text[r.line:]) {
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
	if fence, ok := fenceIn(line, scanContainers(line)); ok {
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
	switch {
	case t == "" || strings.HasPrefix(t, "#"):
		r.block = end
	case startsBlock.MatchString(t):
		r.block = r.line
	}
}

// commit updates committed after new complete lines.
func (r *StreamRenderer) commit() {
	limit := r.line
	if r.table == tableHeld {
		limit = r.held
	}
	if r.block < limit {
		if open := openInline(r.text.String()[r.block:limit]); open >= 0 {
			limit = r.block + open
		}
	}
	// A line that starts a new block can only release text, never take
	// back what was sent.
	r.committed = max(r.committed, limit)
}

// openInline returns the offset of the first emphasis, code span or link in
// text that is not closed in it, or -1.
func openInline(text string) int {
	type opener struct {
		char byte
		at   int
	}
	var stack []opener
	for i := 0; i < len(text); {
		switch c := text[i]; c {
		case '\\':
			i += 2
		case '`':
			run := leadingRun(text[i:])
			end := codeSpanEnd(text[i+len(run):], run)
			if end < 0 {
				if len(stack) > 0 {
					return stack[0].at
				}
				return i
			}
			i += len(run) + end
		case '*', '_', '~':
			run := leadingRun(text[i:])
			end := i + len(run)
			before := i > 0 && !isSpace(text[i-1])
			after := end < len(text) && !isSpace(text[end])
			if c == '_' && before && after && isWordRune(rune(text[i-1])) && isWordRune(rune(text[end])) || c == '~' && len(run) < 2 {
				i = end // snake_case, or "~5 minutes"
				continue
			}
			// Each marker closes the innermost one like it, and what is left
			// opens. Anything opened in between was literal.
			left := len(run)
			for before && left > 0 {
				j := len(stack) - 1
				for j >= 0 && stack[j].char != c && stack[j].char != '[' {
					j--
				}
				if j < 0 || stack[j].char != c {
					break
				}
				stack = stack[:j]
				left--
			}
			for ; after && left > 0; left-- {
				stack = append(stack, opener{c, end - left})
			}
			i = end
		case '[':
			stack = append(stack, opener{c, i})
			i++
		case ']':
			j := len(stack) - 1
			for j >= 0 && stack[j].char != '[' {
				j--
			}
			i++
			if j < 0 {
				continue
			}
			if i < len(text) && text[i] == '(' {
				n := strings.IndexAny(text[i:], ")\n")
				if n < 0 || text[i+n] == '\n' {
					return stack[0].at // the URL is still arriving
				}
				i += n + 1
			}
			stack = stack[:j]
		default:
			i++
		}
	}
	if len(stack) > 0 {
		return stack[0].at
	}
	return -1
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

// startsBlock matches a line that starts a new list item or quote.
var startsBlock = regexp.MustCompile(`^(?:[-*+]|\d{1,9}[.)]|>)(?:\s|$)`)

var (
	tableRow       = regexp.MustCompile(`^\|.*\|$`)
	tableSeparator = regexp.MustCompile(`^\|[\s:]*-+[\s:]*(\|[\s:]*-+[\s:]*)*\|$`)
)
