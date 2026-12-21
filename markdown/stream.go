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
// The zero value is ready to use. A StreamRenderer is not safe for
// concurrent use.
type StreamRenderer struct {
	text     strings.Builder
	finished bool
}

// Push appends a piece of Markdown.
func (r *StreamRenderer) Push(chunk string) { r.text.WriteString(chunk) }

// Text returns everything pushed so far, unchanged.
func (r *StreamRenderer) Text() string { return r.text.String() }

// Render returns the Markdown to show now.
func (r *StreamRenderer) Render() string {
	text := r.text.String()
	if r.finished || insideFence(text) {
		return Heal(text)
	}
	return Heal(committablePrefix(text))
}

// Committable returns the Markdown that is safe to send to a platform that
// can only append to a message, such as a native streaming API. It is
// returned unhealed, and each result begins with the one before: table rows
// are held back until their separator line arrives, and so is a partial line
// that could start a table row. After Finish it is everything pushed.
func (r *StreamRenderer) Committable() string {
	text := r.text.String()
	if r.finished {
		return text
	}
	if i := strings.LastIndexByte(text, '\n'); strings.HasPrefix(strings.TrimSpace(text[i+1:]), "|") {
		text = text[:i+1]
	}
	return committablePrefix(text)
}

// Finish marks the stream complete and returns the final Markdown.
func (r *StreamRenderer) Finish() string {
	r.finished = true
	return r.Render()
}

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

// committablePrefix drops the trailing incomplete line, and holds back table
// rows whose separator line has not arrived.
func committablePrefix(text string) string {
	endsWithNewline := strings.HasSuffix(text, "\n")
	lines := strings.Split(text, "\n")
	if !endsWithNewline {
		lines = lines[:len(lines)-1]
	} else if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	held, separator := 0, false
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			break
		}
		if tableSeparator.MatchString(l) {
			separator = true
			break
		}
		if !tableRow.MatchString(l) {
			break
		}
		held++
	}
	if separator || held == 0 {
		return text
	}
	kept := lines[:len(lines)-held]
	out := strings.Join(kept, "\n")
	if len(kept) > 0 {
		out += "\n"
	}
	return out
}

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
