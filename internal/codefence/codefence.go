// Package codefence rewrites the ``` code fences of Slack-style chat markup
// (WhatsApp, Twilio, Google Chat) into CommonMark fences.
//
// Those platforms treat the text right after an opening ``` as code, where
// CommonMark reads it as the fence's info string and drops it. Normalize
// moves each paired fence onto its own lines so a CommonMark parser keeps
// the code. What the platform shows literally stays plain text: an unpaired
// ```, a ``` inside an inline code span and a ``` on a blockquote line.
package codefence

import "strings"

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
		segment := text[textStart:end]
		if movedToOwnLine {
			segment = escapeLeadingBlockMarker(segment)
			movedToOwnLine = false
		}
		out.WriteString(convertText(segment))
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

// EscapeRules escapes the lines of Markdown text, outside code fences, that
// hold nothing but dashes, equals signs, asterisks or underscores. Markdown
// reads one as a rule, or as making a heading of the line above, and its
// characters are then gone from the text.
func EscapeRules(text string) string {
	lines := strings.Split(text, "\n")
	open := "" // the marker of the fence the line is in
	for i, line := range lines {
		rest := strings.TrimLeft(line, " ")
		if open != "" {
			if end, ok := strings.CutPrefix(strings.TrimSpace(line), open); ok && strings.Trim(end, open[:1]) == "" {
				open = ""
			}
			continue
		}
		if open = opensFence(rest); open == "" && len(line)-len(rest) < 4 && isRule(rest) {
			lines[i] = line[:len(line)-len(rest)] + `\` + rest
		}
	}
	return strings.Join(lines, "\n")
}

// opensFence returns the marker of the code fence that line opens, also in a
// list item or a quote, or "".
func opensFence(line string) string {
	line = strings.TrimLeft(line, " \t>-+*.)0123456789")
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
