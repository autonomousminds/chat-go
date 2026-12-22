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

var (
	tableRow       = regexp.MustCompile(`^\|.*\|$`)
	tableSeparator = regexp.MustCompile(`^\|[\s:]*-+[\s:]*(\|[\s:]*-+[\s:]*)*\|$`)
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
