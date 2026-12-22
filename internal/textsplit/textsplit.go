// Package textsplit splits text into the several messages that a platform
// with a message size limit needs for it.
package textsplit

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// UTF16 splits text into pieces of at most limit UTF-16 code units, the
// unit WhatsApp, Twilio and Messenger count in.
//
// Each piece ends at a paragraph break in its second half if there is one,
// else at a line break, else at the last space, so words and URLs stay whole,
// and at the limit only inside a word longer than it. Whitespace around a cut
// is dropped, but not the indentation of the next line.
// Text within the limit is one piece, even when empty.
func UTF16(text string, limit int) []string {
	return split(text, limit, func(r rune) int {
		if r > 0xFFFF {
			return 2
		}
		return 1
	})
}

// Bytes splits text as UTF16 does, into pieces of at most limit bytes of
// UTF-8, the unit Instagram counts in.
func Bytes(text string, limit int) []string { return split(text, limit, utf8.RuneLen) }

func split(text string, limit int, width func(rune) int) []string {
	var pieces []string
	for {
		end, half := measure(text, limit, width)
		if end == len(text) {
			break
		}
		cut := cutPoint(text, end, half, func(s string) bool {
			n, _ := measure(s, limit, width)
			return n == len(s)
		})
		if piece := strings.TrimRightFunc(text[:cut], unicode.IsSpace); piece != "" {
			pieces = append(pieces, piece)
		}
		text = trimStart(text[cut:])
	}
	if text != "" || len(pieces) == 0 {
		pieces = append(pieces, text)
	}
	return pieces
}

// measure returns the byte offsets where the longest prefix of text within
// limit ends and where its second half starts. A first character wider than
// limit is taken whole, so that splitting always advances.
func measure(text string, limit int, width func(rune) int) (end, half int) {
	used := 0
	for i, r := range text {
		if used < limit/2 {
			half = i
		}
		used += width(r)
		if used > limit && i > 0 {
			return i, half
		}
	}
	return len(text), half
}

// cutPoint returns where to cut text, whose first end bytes fit. A break
// before half would make too short a piece, unless the only other choice is
// inside a word that would fit in a piece of its own. A break right at end
// counts: the whitespace is dropped, so it need not fit.
func cutPoint(text string, end, half int, fits func(string) bool) int {
	for _, sep := range []string{"\n\n", "\n"} {
		window := text[:min(len(text), end+len(sep))]
		if i := strings.LastIndex(window, sep); i > half {
			return i
		}
	}
	if r, _ := utf8.DecodeRuneInString(text[end:]); unicode.IsSpace(r) {
		return end
	}
	space := strings.LastIndexFunc(text[:end], unicode.IsSpace)
	if space > half {
		return space
	}
	if space > 0 {
		word := strings.TrimLeftFunc(text[space:], unicode.IsSpace)
		if i := strings.IndexFunc(word, unicode.IsSpace); i >= 0 {
			word = word[:i]
		}
		if fits(word) {
			return space
		}
	}
	return end
}

// trimStart drops the whitespace that starts s, except the indentation of
// its first line with text.
func trimStart(s string) string {
	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	blank := s[:len(s)-len(trimmed)]
	if i := strings.LastIndexByte(blank, '\n'); i >= 0 && trimmed != "" {
		return s[i+1:]
	}
	return trimmed
}
