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
// else at a line break, else at a space, so words and URLs stay whole, and
// at the limit only inside a longer word. Whitespace around a cut is dropped.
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
		cut := cutPoint(text, end, half)
		if piece := strings.TrimRightFunc(text[:cut], unicode.IsSpace); piece != "" {
			pieces = append(pieces, piece)
		}
		text = strings.TrimLeftFunc(text[cut:], unicode.IsSpace)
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
// before half would make too short a piece. A break right at end counts: the
// whitespace is dropped, so it need not fit.
func cutPoint(text string, end, half int) int {
	for _, sep := range []string{"\n\n", "\n"} {
		window := text[:min(len(text), end+len(sep))]
		if i := strings.LastIndex(window, sep); i > half {
			return i
		}
	}
	if r, _ := utf8.DecodeRuneInString(text[end:]); unicode.IsSpace(r) {
		return end
	}
	if i := strings.LastIndexFunc(text[:end], unicode.IsSpace); i > half {
		return i
	}
	return end
}
