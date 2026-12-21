// Package linktext truncates plain text without breaking a URL in it.
//
// A shortened URL still looks tappable but opens a different address, so
// when a cut would land inside a URL that has other text in front of it, the
// whole URL is left out instead.
package linktext

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxURLLength bounds how far a parenthesized destination is followed.
const maxURLLength = 2048

// maxScheme is the longest URL scheme recognised, which keeps the search
// linear on a long word.
const maxScheme = 32

// TruncateBytes cuts s to at most n bytes of UTF-8, ending with "..." when it
// is cut.
func TruncateBytes(s string, n int) string {
	return truncate(s, n, "...", utf8.RuneLen)
}

// TruncateUTF16 cuts s to at most n UTF-16 code units, the unit JavaScript
// and many platform limits count in, ending with "…" when it is cut.
func TruncateUTF16(s string, n int) string {
	return truncate(s, n, "…", func(r rune) int {
		if r > 0xFFFF {
			return 2
		}
		return 1
	})
}

func truncate(s string, limit int, suffix string, measure func(rune) int) string {
	size := func(s string) int {
		n := 0
		for _, r := range s {
			n += measure(r)
		}
		return n
	}
	if size(s) <= limit {
		return s
	}
	available := limit - size(suffix)
	if available <= 0 {
		return prefix(suffix, limit, measure)
	}
	end := len(prefix(s, available, measure))
	return s[:endBeforeSplitURL(s, end)] + suffix
}

// prefix returns the longest start of s that measures at most limit.
func prefix(s string, limit int, measure func(rune) int) string {
	used := 0
	for i, r := range s {
		if used += measure(r); used > limit {
			return s[:i]
		}
	}
	return s
}

// endBeforeSplitURL moves a cut at end back to before the URL it splits. The
// cut stays where it is when it splits no URL, or when nothing would be left
// in front of it.
func endBeforeSplitURL(s string, end int) int {
	wordStart := end
	for wordStart > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:wordStart])
		if unicode.IsSpace(r) {
			break
		}
		wordStart -= size
	}
	for from := wordStart; ; {
		start := urlStart(s, from, end)
		if start < 0 {
			return end
		}
		if start == end {
			// The URL is cut off whole, so its opening parenthesis goes with it.
			if start > 0 && s[start-1] == '(' {
				return endBeforeURL(s, start, end)
			}
			return end
		}
		stop := urlEnd(s, start)
		if end < stop {
			if isWholeURL(s[start:end], s[end:stop]) {
				return end
			}
			return endBeforeURL(s, start, end)
		}
		from = max(stop, start+1)
	}
}

// urlStart returns the first index in [from, limit] where a URL starts, or
// -1. A URL starts with "scheme://", "www.", "mailto:", "tel:" or "sms:"
// anywhere, and with any other "scheme:" or "//" right after "(", which is
// where plain text writes a link destination.
func urlStart(s string, from, limit int) int {
	for i := from; i <= limit && i < len(s); i++ {
		if !isASCIILetter(s[i]) && s[i] != '/' {
			continue
		}
		scheme := schemeEnd(s, i)
		if scheme > i && strings.HasPrefix(s[scheme:], "://") {
			return i
		}
		if (i == 0 || !isASCIIAlnum(s[i-1])) && hasFoldPrefix(s[i:], "www.", "mailto:", "tel:", "sms:") {
			return i
		}
		if i > 0 && s[i-1] == '(' {
			next := -1
			switch {
			case scheme > i && scheme < len(s) && s[scheme] == ':':
				next = scheme + 1
			case strings.HasPrefix(s[i:], "//"):
				next = i + 2
			}
			if next >= 0 && next < len(s) && !startsWithSpace(s[next:]) {
				return i
			}
		}
	}
	return -1
}

// schemeEnd returns where a scheme starting at i ends, or i when there is
// none or it is longer than maxScheme.
func schemeEnd(s string, i int) int {
	if !isASCIILetter(s[i]) {
		return i
	}
	j := i + 1
	for j < len(s) && j-i <= maxScheme && isSchemeChar(s[j]) {
		j++
	}
	if j-i > maxScheme {
		return i
	}
	return j
}

// urlEnd returns where the URL that starts at start ends. A destination
// written as "(url)" ends at its closing parenthesis, whatever characters it
// holds. Any other URL ends with its run of URL characters, so that unspaced
// text after it, such as Japanese or Chinese, is not taken for part of it.
func urlEnd(s string, start int) int {
	if start > 0 && s[start-1] == '(' {
		depth := 0
		limit := min(len(s), start+maxURLLength)
		for i := start; i < limit; {
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				break
			}
			switch r {
			case '(':
				depth++
			case ')':
				if depth == 0 {
					return i
				}
				depth--
			}
			i += size
		}
	}
	stop := start
	for stop < len(s) && isURLChar(s[stop]) {
		stop++
	}
	return stop
}

// isWholeURL reports whether url is complete when only rest follows it: rest
// is closing punctuation, and none of it closes a bracket that url opened.
func isWholeURL(url, rest string) bool {
	if strings.Trim(rest, `.,;:!?'")]}`) != "" {
		return false
	}
	for _, pair := range [...][2]string{{"(", ")"}, {"[", "]"}, {"{", "}"}} {
		if strings.Count(url, pair[0]) > strings.Count(url, pair[1]) {
			return false
		}
	}
	return true
}

// endBeforeURL cuts before the URL at start, and before its opening
// parenthesis, unless nothing would be left.
func endBeforeURL(s string, start, end int) int {
	dropFrom := start
	if start > 0 && s[start-1] == '(' {
		dropFrom--
	}
	if kept := len(strings.TrimRightFunc(s[:dropFrom], unicode.IsSpace)); kept > 0 {
		return kept
	}
	return end
}

func hasFoldPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if len(s) >= len(p) && strings.EqualFold(s[:len(p)], p) {
			return true
		}
	}
	return false
}

func startsWithSpace(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

// isURLChar reports whether c is printable ASCII other than the space, '"',
// '<' and '>'.
func isURLChar(c byte) bool {
	return '!' <= c && c <= '~' && c != '"' && c != '<' && c != '>'
}

func isSchemeChar(c byte) bool  { return isASCIIAlnum(c) || c == '+' || c == '.' || c == '-' }
func isASCIIAlnum(c byte) bool  { return isASCIILetter(c) || '0' <= c && c <= '9' }
func isASCIILetter(c byte) bool { return 'a' <= c|0x20 && c|0x20 <= 'z' }
