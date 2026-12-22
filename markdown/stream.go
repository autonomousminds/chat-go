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
	// fence is the marker of the open code fence, such as "```", or "".
	fence string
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
	switch {
	case r.finished:
	case r.fence != "":
		return r.closeFence(text)
	case r.table == tableHeld:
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
	if r.finished || r.fence != "" {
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
	if r.fence != "" {
		if closesFence(t, r.fence) {
			r.fence = ""
		}
		r.block = end
		return
	}
	if marker := opensFence(t); marker != "" {
		r.fence, r.block, r.table = marker, end, noTable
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

// closeFence closes the open code fence at the end of text.
func (r *StreamRenderer) closeFence(text string) string {
	last := strings.TrimSpace(text[r.line:])
	if closesFence(last, r.fence) {
		return text
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + r.fence
}

// opensFence returns the marker of the code fence that the trimmed line
// opens, or "". Models indent fences inside lists, so unlike CommonMark it
// accepts any indentation.
func opensFence(line string) string {
	marker := leadingRun(line)
	if len(marker) < 3 || marker[0] != '`' && marker[0] != '~' {
		return ""
	}
	if marker[0] == '`' && strings.Contains(line[len(marker):], "`") {
		return "" // inline code
	}
	return marker
}

// closesFence reports whether the trimmed line closes a fence opened with
// marker.
func closesFence(line, marker string) bool {
	run := leadingRun(line)
	return len(run) >= len(marker) && run[0] == marker[0] && len(run) == len(line)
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

// Heal closes the Markdown constructs left open at the end of a partial
// document: code fences, inline code, bold, italic and strikethrough. A link
// whose URL has not arrived yet is shown as its label.
func Heal(s string) string {
	if insideFence(s) {
		if !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		return s + "```"
	}
	s = healLink(s)
	var closers []string
	// Inline code first: markers inside it don't count.
	if strings.Count(stripFencedBlocks(s), "`")%2 == 1 {
		closers = append(closers, "`")
	}
	plain := stripCode(s)
	for _, m := range []string{"**", "__", "~~"} {
		if strings.Count(plain, m)%2 == 1 && !strings.HasSuffix(strings.TrimRight(s, " "), m) {
			closers = append(closers, m)
		}
		plain = strings.ReplaceAll(plain, m, "")
	}
	for _, m := range []string{"*", "_"} {
		if countEmphasis(plain, m[0])%2 == 1 {
			closers = append(closers, m)
		}
	}
	if len(closers) == 0 {
		return s
	}
	s = strings.TrimRight(s, " ")
	for i := len(closers) - 1; i >= 0; i-- {
		s += closers[i]
	}
	return s
}

var (
	tableRow       = regexp.MustCompile(`^\|.*\|$`)
	tableSeparator = regexp.MustCompile(`^\|[\s:]*-+[\s:]*(\|[\s:]*-+[\s:]*)*\|$`)
	openLink       = regexp.MustCompile(`\[([^\]\n]*)\]\([^)\s]*$|\[([^\]\n]*)$`)
	inlineCode     = regexp.MustCompile("`[^`\n]*`")
)

func insideFence(text string) bool {
	inside := false
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inside = !inside
		}
	}
	return inside
}

func healLink(s string) string {
	loc := openLink.FindStringSubmatchIndex(s)
	if loc == nil {
		return s
	}
	label := ""
	switch {
	case loc[2] >= 0:
		label = s[loc[2]:loc[3]]
	case loc[4] >= 0:
		label = s[loc[4]:loc[5]]
	}
	return s[:loc[0]] + label
}

func stripFencedBlocks(s string) string {
	var b strings.Builder
	inside := false
	for _, line := range strings.SplitAfter(s, "\n") {
		t := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inside = !inside
			continue
		}
		if !inside {
			b.WriteString(line)
		}
	}
	return b.String()
}

func stripCode(s string) string {
	s = stripFencedBlocks(s)
	s = inlineCode.ReplaceAllString(s, "")
	if i := strings.LastIndexByte(s, '`'); i >= 0 {
		s = s[:i]
	}
	return s
}

// countEmphasis counts single emphasis markers, ignoring list bullets and
// markers inside words such as snake_case.
func countEmphasis(s string, marker byte) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] != marker {
			continue
		}
		atLineStart := i == 0 || s[i-1] == '\n'
		if marker == '*' && atLineStart && i+1 < len(s) && s[i+1] == ' ' {
			continue // list bullet
		}
		if marker == '_' && i > 0 && i+1 < len(s) && isWordRune(rune(s[i-1])) && isWordRune(rune(s[i+1])) {
			continue
		}
		n++
	}
	return n
}
