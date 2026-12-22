// Package codefence rewrites the ``` code fences of Slack-style chat markup
// (WhatsApp, Twilio, Google Chat) into CommonMark fences.
//
// Those platforms treat the text right after an opening ``` as code, where
// CommonMark reads it as the fence's info string and drops it. Normalize
// moves each paired fence onto its own lines so a CommonMark parser keeps
// the code. What the platform shows literally stays plain text: an unpaired
// ```, a ``` inside an inline code span and a ``` on a blockquote line.
package codefence

import (
	"regexp"
	"strings"
)

const fence = "```"

// Normalize rewrites the paired fences of text onto their own lines.
// convertText, if not nil, converts each run of text outside the fences to
// standard Markdown; the code between fences is never converted.
//
// Text that a closing fence pushes onto a new line has its leading block
// marker escaped, so CommonMark cannot turn it into a quote, heading, list
// or another fence.
func Normalize(text string, convertText func(string) string) string {
	if convertText == nil {
		convertText = func(s string) string { return s }
	}
	if !strings.Contains(text, fence) {
		return convertText(text)
	}

	var out strings.Builder
	textStart, cursor := 0, 0
	movedToOwnLine := false
	flushText := func(end int) {
		segment := convertText(text[textStart:end])
		if movedToOwnLine {
			segment = escapeLeadingBlockMarker(segment)
			movedToOwnLine = false
		}
		out.WriteString(segment)
	}

	for cursor < len(text) {
		if text[cursor] != '`' {
			cursor++
			continue
		}
		if !strings.HasPrefix(text[cursor:], fence) {
			if end := InlineCodeEnd(text, cursor); end != -1 {
				cursor = end
			} else {
				cursor++
			}
			continue
		}
		contentStart := cursor + len(fence)
		closeAt := strings.Index(text[contentStart:], fence)
		if closeAt == -1 || onBlockquoteLine(text, cursor) {
			cursor = contentStart // shown literally
			continue
		}
		contentEnd := contentStart + closeAt

		flushText(cursor)
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
		content := text[contentStart:contentEnd]
		out.WriteString(fence)
		if !strings.HasPrefix(content, "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(fence)

		cursor = contentEnd + len(fence)
		textStart = cursor
		if cursor < len(text) && text[cursor] != '\n' {
			out.WriteByte('\n')
			movedToOwnLine = true
		}
	}
	flushText(len(text))
	return out.String()
}

// MapText returns text with prose applied to each run of it outside inline
// code and paired fences, and code applied to each run inside them, which
// keeps its backticks.
func MapText(text string, prose, code func(string) string) string {
	var out strings.Builder
	start := 0
	for i := 0; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		skip, end := 1, -1
		if strings.HasPrefix(text[i:], fence) {
			skip = len(fence)
			if n := strings.Index(text[i+skip:], fence); n >= 0 {
				end = i + skip + n + len(fence)
			}
		} else {
			end = InlineCodeEnd(text, i)
		}
		if end < 0 {
			i += skip
			continue
		}
		out.WriteString(prose(text[start:i]))
		out.WriteString(code(text[i:end]))
		i, start = end, end
	}
	out.WriteString(prose(text[start:]))
	return out.String()
}

// MapURLs returns text with url applied to each web address in it, without
// the punctuation or markers after it, and rest to what is between them.
func MapURLs(text string, url, rest func(string) string) string {
	var out strings.Builder
	done := 0
	for _, loc := range webURL.FindAllStringIndex(text, -1) {
		out.WriteString(rest(text[done:loc[0]]))
		out.WriteString(url(text[loc[0]:loc[1]]))
		done = loc[1]
	}
	out.WriteString(rest(text[done:]))
	return out.String()
}

var webURL = regexp.MustCompile(`https?://[^\s<>|]*[^\s<>|*_~.,;:!?'")]`)

// EscapeBackslashes escapes the backslashes of text without code that
// Markdown would drop: those before a punctuation character or at the end of
// a line, and those next to each other, as in \\server\_share. A marker right
// after one marks nothing in Markdown, and stays that way.
func EscapeBackslashes(text string) string {
	if !strings.Contains(text, `\`) {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(text); {
		if text[i] != '\\' {
			out.WriteByte(text[i])
			i++
			continue
		}
		rest := strings.TrimLeft(text[i:], `\`)
		n := len(text) - i - len(rest)
		i += n
		if n > 1 || rest == "" || rest[0] == '\n' || isPunct(rest[0]) {
			n *= 2
		}
		out.WriteString(strings.Repeat(`\`, n))
		if rest != "" && strings.IndexByte("*_~", rest[0]) >= 0 {
			out.WriteByte('\\')
		}
	}
	return out.String()
}

// EscapeRules escapes the lines of text, outside code fences, that Markdown
// would not show as they are, also in a quote:
//
//   - those that hold nothing but dashes, equals signs, asterisks or
//     underscores, and those that start with number signs and a blank, which
//     make a rule or a heading;
//   - those that hold nothing but the marker of a list item, such as "2.";
//   - those that start with a label and a colon, such as "[note]: x", which
//     define a link;
//   - those that open a code fence that nothing closes.
//
// The characters Markdown takes for markup are gone from the text otherwise.
func EscapeRules(text string) string {
	lines := strings.Split(text, "\n")
	var open openFence // the fence the line is in
	var at position
	for i := 0; i < len(lines) || open.marker != ""; i++ {
		var rest string
		depth := -1 // past the end
		if i < len(lines) {
			rest, depth = cutQuote(lines[i], len(lines[i]))
		}
		if open.marker != "" && depth < open.depth {
			// The text or the quote ends and nothing closed the fence, so it
			// is text, and so is what follows. Indented far enough, it may be
			// code that shows its backticks.
			if !open.code {
				lines[open.line] = escapeFence(lines[open.line], open.marker)
			}
			i, at, open = open.line, open.at, openFence{}
			continue
		}
		if open.marker != "" {
			if open.closedBy(lines[i]) {
				open = openFence{}
				at.padding = min(at.padding, at.indent) // it ends the lists it is not in
			}
			continue
		}
		code := at.next(lines[i])
		if marker := opensFence(rest); marker != "" {
			open = openFence{marker, i, depth, code, at}
		} else if !code {
			lines[i] = escapeLine(lines[i], rest)
		}
	}
	return strings.Join(lines, "\n")
}

// openFence is a code fence that has not been closed yet.
type openFence struct {
	marker string // "" when there is none
	line   int
	depth  int  // of the quotes it is in
	code   bool // its line is indented like code
	at     position
}

// closedBy reports whether line closes the fence. Quote markers beyond those
// of the fence's own quotes are code.
func (f openFence) closedBy(line string) bool {
	line, _ = cutQuote(line, f.depth)
	end, ok := strings.CutPrefix(strings.TrimSpace(line), f.marker)
	return ok && strings.Trim(end, f.marker[:1]) == ""
}

// cutQuote returns line without its indent and up to limit quote markers, and
// how many of those it had.
func cutQuote(line string, limit int) (rest string, depth int) {
	rest = strings.TrimLeft(line, " ")
	for depth < limit && strings.HasPrefix(rest, ">") {
		rest = strings.TrimLeft(rest[1:], " ")
		depth++
	}
	return rest, depth
}

// position follows the lists that the lines of a text are in, since the text
// of an item is indented, and code in it further.
type position struct {
	depth   int  // of the quotes the last line was in
	padding int  // that the text of the list item has
	indent  int  // of the last line's text, in its quote and after list markers
	blank   bool // the last line was
}

// next moves on to line and reports whether it is indented far enough for
// code, on its own or in its quote and list item.
func (p *position) next(line string) (code bool) {
	depth, rest := 0, line
	for {
		inner, quoted := strings.CutPrefix(strings.TrimLeft(rest, " "), ">")
		if !quoted || strings.HasPrefix(rest, "    ") {
			break
		}
		rest = strings.TrimPrefix(inner, " ") // the space belongs to the marker
		depth++
	}
	if depth != p.depth {
		*p = position{depth: depth}
	}
	content := strings.TrimLeft(rest, " ")
	indent := len(rest) - len(content)
	if strings.TrimSpace(content) == "" {
		p.blank = true
		return false
	}
	if p.blank {
		p.padding = min(p.padding, indent) // the line left the item
	}
	p.blank, p.indent = false, indent
	if indent >= p.padding+4 {
		return true
	}
	if n := len(blockMarkers.FindString(content)); n > 0 {
		p.padding, p.indent = indent+n, indent+n
	}
	return false
}

// escapeLine escapes a line outside code for EscapeRules. rest is the
// line without its indent and quote markers.
func escapeLine(line, rest string) string {
	at := len(line) - len(rest)
	if isRule(rest) || isHeading(rest) {
		return line[:at] + `\` + rest
	}
	content := strings.TrimRight(rest, " \t\r")
	n := len(blockMarkers.FindString(content))
	content, at = content[n:], at+n
	switch {
	case definition.MatchString(content):
	case loneMarker.MatchString(content):
		at += max(strings.IndexAny(content, ".)"), 0) // after the number, if any
	default:
		return line
	}
	return line[:at] + `\` + line[at:]
}

var (
	// blockMarkers matches the markers of the list items, and of quotes in
	// them, that a line starts. Text further from its marker is code.
	blockMarkers = regexp.MustCompile(`^(?:> {0,4}|(?:[-+*]|[0-9]{1,9}[.)])[ \t]{1,4})*`)
	// loneMarker matches a list item's marker with nothing after it.
	loneMarker = regexp.MustCompile(`^(?:[-+*]|[0-9]{1,9}[.)])$`)
	// definition matches the start of a link definition.
	definition = regexp.MustCompile(`^\[(?:[^\[\]\\]|\\.)+\]:`)
)

// escapeFence escapes the code fence that marker opens on line.
func escapeFence(line, marker string) string {
	at := strings.Index(line, marker)
	return line[:at] + strings.Repeat(`\`+marker[:1], len(marker)) + line[at+len(marker):]
}

// opensFence returns the marker of the code fence that line opens, also in a
// list item or a quote, or "".
func opensFence(line string) string {
	line = line[len(blockMarkers.FindString(line)):]
	for _, char := range []string{"`", "~"} {
		info := strings.TrimLeft(line, char)
		if n := len(line) - len(info); n >= len(fence) && !(char == "`" && strings.Contains(info, char)) {
			return line[:n]
		}
	}
	return ""
}

// isRule reports whether line is one or more of the same character that can
// draw a rule or underline a heading, with blanks between or after them.
func isRule(line string) bool {
	line = strings.TrimRight(line, " \t\r")
	if line == "" || strings.IndexByte("-=*_", line[0]) < 0 {
		return false
	}
	return strings.Trim(line, line[:1]+" \t") == "" && (line[0] != '=' || strings.Trim(line, "=") == "")
}

// isHeading reports whether line starts with the marker of a heading.
func isHeading(line string) bool {
	rest := strings.TrimLeft(line, "#")
	n := len(line) - len(rest)
	return 1 <= n && n <= 6 && endsMarker(strings.TrimSuffix(rest, "\r"))
}

// isPunct reports whether c is a character that a backslash escapes in
// Markdown.
func isPunct(c byte) bool {
	return '!' <= c && c <= '/' || ':' <= c && c <= '@' || '[' <= c && c <= '`' || '{' <= c && c <= '~'
}

// InlineCodeEnd returns the index after the backtick closing the inline code
// span that opens at i, or -1 when it does not close on the same line.
func InlineCodeEnd(text string, i int) int {
	end := strings.IndexByte(text[i+1:], '`')
	if end == -1 {
		return -1
	}
	if nl := strings.IndexByte(text[i+1:], '\n'); nl != -1 && nl < end {
		return -1
	}
	return i + 1 + end + 1
}

func onBlockquoteLine(text string, i int) bool {
	lineStart := strings.LastIndexByte(text[:i], '\n') + 1
	return strings.HasPrefix(strings.TrimLeft(text[lineStart:i], " \t\n\r\f\v"), ">")
}

// escapeLeadingBlockMarker collapses the leading blanks of text, which could
// otherwise make an indented code block, and escapes a block marker at its
// start.
func escapeLeadingBlockMarker(text string) string {
	rest := strings.TrimLeft(text, " \t")
	prefix := ""
	if len(rest) < len(text) {
		prefix = " "
	}
	if startsWithBlockMarker(rest) {
		return prefix + `\` + rest
	}
	// An ordered list marker: up to nine digits, then "." or ")".
	digits := 0
	for digits < len(rest) && digits < 10 && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits >= 1 && digits <= 9 && digits < len(rest) && (rest[digits] == '.' || rest[digits] == ')') && endsMarker(rest[digits+1:]) {
		return prefix + rest[:digits] + `\` + rest[digits:]
	}
	return prefix + rest
}

// startsWithBlockMarker reports whether s opens a blockquote, heading,
// bullet, fence, thematic break or HTML block.
func startsWithBlockMarker(s string) bool {
	if s == "" {
		return false
	}
	switch c := s[0]; {
	case c == '<' || c == '>':
		return true
	case c == '#':
		n := len(s) - len(strings.TrimLeft(s, "#"))
		if n <= 6 && endsMarker(s[n:]) {
			return true
		}
	case c == '`' || c == '~':
		if len(s)-len(strings.TrimLeft(s, string(c))) >= 3 {
			return true
		}
	}
	if (s[0] == '-' || s[0] == '+' || s[0] == '*') && endsMarker(s[1:]) {
		return true
	}
	return isThematicBreak(s)
}

// isThematicBreak reports whether the first line of s is three or more of
// '-', '*' or '_', each followed by optional blanks.
func isThematicBreak(s string) bool {
	line, _, _ := strings.Cut(s, "\n")
	marks := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '-', '*', '_':
			marks++
		case ' ', '\t':
			if marks == 0 {
				return false
			}
		default:
			return false
		}
	}
	return marks >= 3
}

// endsMarker reports whether rest, the text after a marker, starts with a
// blank or a newline or is empty.
func endsMarker(rest string) bool {
	return rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n'
}
