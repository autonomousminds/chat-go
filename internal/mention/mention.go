// Package mention finds bare @name mentions in outgoing text, for adapters
// that turn them into platform mentions.
//
// A naive /@(\w+)/ rewrite mangles email addresses, @handles in URLs and
// mentions inside code. ReplaceBare scans the text once and skips inline code
// and fenced code, URLs with an http(s) scheme, schemeless hosts followed by a
// path (example.com/@x), and existing angle-bracket tokens (<@U1>, <at>…</at>).
// Only an @ at a word boundary followed by a word character is a mention,
// which may have accents.
package mention

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ReplaceBare returns text with every bare mention replaced by what replace
// returns for it. replace gets the mention with its @ and the bare name.
func ReplaceBare(text string, replace func(mention, name string) string) string {
	var b strings.Builder
	replaceRange(&b, text, 0, len(text), replace, true)
	return b.String()
}

// MaskCode returns text with every inline code span and fenced code block
// replaced by replacement, so a scan of the result cannot read a token
// inside code. It uses ReplaceBare's rules: an unterminated fence and an
// inline span that crosses a line break are not code.
func MaskCode(text, replacement string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		if end := codeEnd(text, i, len(text)); end > i {
			b.WriteString(replacement)
			i = end
			continue
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}

func replaceRange(b *strings.Builder, text string, start, end int, replace func(string, string) string, angles bool) {
	for i := start; i < end; {
		if e := codeEnd(text, i, end); e > i {
			b.WriteString(text[i:e])
			i = e
			continue
		}
		if angles && text[i] == '<' {
			j := i + 1
			for j < end && text[j] != '>' && text[j] != '\n' && text[j] != '\r' {
				j++
			}
			if j < end && text[j] == '>' {
				b.WriteString(text[i : j+1])
				i = j + 1
				continue
			}
			replaceRange(b, text, i, j, replace, false)
			i = j
			continue
		}
		if e := urlEnd(text, i, end); e > i {
			b.WriteString(text[i:e])
			i = e
			continue
		}
		if e := hostEnd(text, i, end); e > i {
			b.WriteString(text[i:e])
			i = e
			continue
		}
		if text[i] == '@' && (i == 0 || text[i-1] != '<' && !endsInWord(text[:i])) && wordLen(text[i+1:end]) > 0 {
			j := i + 1
			for n := wordLen(text[j:end]); n > 0; n = wordLen(text[j:end]) {
				j += n
			}
			b.WriteString(replace(text[i:j], text[i+1:j]))
			i = j
			continue
		}
		b.WriteByte(text[i])
		i++
	}
}

// codeEnd returns the end of the code span or fence that starts at i, or i
// when none does.
func codeEnd(text string, i, end int) int {
	if text[i] != '`' {
		return i
	}
	marker := "`"
	if strings.HasPrefix(text[i:], "```") {
		marker = "```"
	}
	start := i + len(marker)
	closing := strings.Index(text[start:], marker)
	if closing < 0 || start+closing >= end {
		return i
	}
	closing += start
	if marker == "`" && strings.Contains(text[start:closing], "\n") {
		return i
	}
	return closing + len(marker)
}

// urlEnd returns the end of the http(s) URL that starts at i, or i.
func urlEnd(text string, i, end int) int {
	prefix := 0
	switch {
	case hasPrefixFold(text[i:], "https://"):
		prefix = len("https://")
	case hasPrefixFold(text[i:], "http://"):
		prefix = len("http://")
	}
	if prefix == 0 || i+prefix >= end {
		return i
	}
	j := i + prefix
	for j < end && !isBoundary(text, j) {
		j++
	}
	return j
}

// hostEnd returns the end of a schemeless host with a path, such as
// example.com/@team, that starts at i, or i.
func hostEnd(text string, i, end int) int {
	if !isAlnum(text[i]) || i > 0 && isHost(text[i-1]) {
		return i
	}
	j := i
	for j < end && isHost(text[j]) {
		j++
	}
	if j >= len(text) || text[j] != '/' && text[j] != '?' && text[j] != '#' {
		return i
	}
	host := text[i:j]
	dot := strings.LastIndexByte(host, '.')
	if dot <= 0 {
		return i
	}
	suffix := host[dot+1:]
	if len(suffix) < 2 {
		return i
	}
	for k := range len(suffix) {
		if !isLetter(suffix[k]) {
			return i
		}
	}
	j++
	for j < end && !isBoundary(text, j) {
		j++
	}
	return j
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// isBoundary reports whether the character at i ends a URL: an angle
// bracket or white space.
func isBoundary(text string, i int) bool {
	if text[i] == '<' || text[i] == '>' {
		return true
	}
	r, _ := utf8.DecodeRuneInString(text[i:])
	return unicode.IsSpace(r)
}

// wordLen returns the length of the word character that s starts with, or 0.
func wordLen(s string) int {
	if r, n := utf8.DecodeRuneInString(s); n > 0 && isWord(r) {
		return n
	}
	return 0
}

func endsInWord(s string) bool {
	r, _ := utf8.DecodeLastRuneInString(s)
	return isWord(r)
}

// isWord reports whether r can be part of a name. Of the letters outside
// ASCII, those of scripts that put spaces between words can: in others the
// text around a mention may touch it.
func isWord(r rune) bool {
	if r < utf8.RuneSelf {
		return r == '_' || isAlnum(byte(r))
	}
	return unicode.In(r, unicode.Latin, unicode.Greek, unicode.Cyrillic, unicode.Mn)
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isAlnum(c byte) bool  { return isLetter(c) || c >= '0' && c <= '9' }
func isHost(c byte) bool   { return isAlnum(c) || c == '.' || c == '-' }
