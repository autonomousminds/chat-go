// Package emphasis converts the single-marker emphasis of Slack-style
// markup, *bold* and ~strike~, to CommonMark's **bold** and ~~strike~~.
//
// Slack and Google Chat format a pair of markers only when a non-space
// character sits directly inside each, so 2 * 3 stays literal. Callers mask
// code and other spans the platform does not format before calling Find.
package emphasis

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Find records in markers the byte offsets of each pair of marker
// characters in s that the platform formats: an opening marker not preceded
// by any byte of notBefore, a run of text on one line that starts and ends
// with a non-space character, and a closing marker not followed by any byte
// of notAfter.
func Find(s string, marker byte, notBefore, notAfter string, markers map[int]bool) {
	for open := 0; open < len(s); open++ {
		if s[open] != marker || open > 0 && strings.IndexByte(notBefore, s[open-1]) >= 0 {
			continue
		}
		// The content cannot hold the marker, so the closing marker is the
		// next one on the line.
		end := strings.IndexAny(s[open+1:], string(marker)+"\n")
		if end <= 0 {
			continue
		}
		closing := open + 1 + end
		if s[closing] != marker {
			continue
		}
		first, _ := utf8.DecodeRuneInString(s[open+1:])
		last, _ := utf8.DecodeLastRuneInString(s[:closing])
		if unicode.IsSpace(first) || unicode.IsSpace(last) {
			continue
		}
		if closing+1 < len(s) && strings.IndexByte(notAfter, s[closing+1]) >= 0 {
			continue
		}
		markers[open], markers[closing] = true, true
		open = closing
	}
}

// Double returns text with the byte at each offset in markers written
// twice.
func Double(text string, markers map[int]bool) string {
	if len(markers) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text) + len(markers))
	for i := range len(text) {
		b.WriteByte(text[i])
		if markers[i] {
			b.WriteByte(text[i])
		}
	}
	return b.String()
}
