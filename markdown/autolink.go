package markdown

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// bareURLs links http://, https:// and www. addresses written without
// markup, as GitHub does. goldmark's own extension misses many: hosts without
// a dot (localhost), paths outside ASCII, and addresses after a quote, a
// colon or a non-ASCII letter.
//
// Only addresses that start a line or follow a space or ASCII punctuation
// are found while parsing, which keeps the "_" and "*" in them from becoming
// emphasis; linkAddresses finds the rest.
type bareURLs struct{}

func (bareURLs) Extend(m goldmark.Markdown) {
	// After every other inline parser: "[" and "<" may open their own links.
	m.Parser().AddOptions(parser.WithInlineParsers(util.Prioritized(bareURLParser{}, 999)))
}

type bareURLParser struct{}

// Trigger returns the characters an address can follow. A space stands for
// any white space and for the start of a line, and a backslash for the
// character it escapes.
func (bareURLParser) Trigger() []byte { return []byte(" !\"#$%&'()*+,-./:;<=>?@[\\]^_{|}~") }

func (bareURLParser) Parse(parent gast.Node, block text.Reader, pc parser.Context) gast.Node {
	if pc.IsInLinkLabel() {
		return nil
	}
	line, segment := block.PeekLine()
	before := 0
	if len(line) > 0 && (util.IsSpace(line[0]) || util.IsPunct(line[0])) {
		before = 1
		if line[0] == '\\' && len(line) > 1 && util.IsPunct(line[1]) {
			before = 2
		}
	}
	// Most characters are not followed by an address: look before copying.
	if len(line) == before || !strings.ContainsRune("hHwW", rune(line[before])) {
		return nil
	}
	address := string(line[before:min(len(line), before+len("https://"))])
	if !startsURL(address) || before > 0 && line[before-1] == '@' && isWWW(address) {
		return nil // "me@www.example.com" is an email address
	}
	address = string(line[before:])
	n := bareURL(address)
	if before == 2 {
		n = beforeEscape(address, n)
	}
	if n == 0 {
		return nil
	}
	start := segment.Start + before
	if before > 0 {
		gast.MergeOrAppendTextSegment(parent, text.NewSegment(segment.Start, start))
	}
	block.Advance(before + n)
	link := gast.NewAutoLink(gast.AutoLinkURL, gast.NewTextSegment(text.NewSegment(start, start+n)))
	if isWWW(address) {
		link.Protocol = []byte("http")
	}
	return link
}

// beforeEscape returns how much of the address in s[:n] to link when an escaped
// character is in front of it, as in `\[https://example.com\]`. The escaped
// character that ends it is not part of it. With others inside, the text is
// escaped as a whole, and left to linkAddresses, which sees it unescaped.
func beforeEscape(s string, n int) int {
	for i := range n {
		if s[i] == '\\' && i+1 < len(s) && util.IsPunct(s[i+1]) {
			if i+2 < n {
				return 0
			}
			return i
		}
	}
	return n
}

// linkAddresses replaces the bare URLs and email addresses left in the text
// under p with links.
func linkAddresses(p Parent) {
	var out []Node
	for _, n := range p.Nodes() {
		switch n := n.(type) {
		case *Text:
			for _, part := range linkMatches(n.Value, urlStart, urlAt) {
				if t, ok := part.(*Text); ok {
					out = append(out, linkMatches(t.Value, email, emailAt)...)
				} else {
					out = append(out, part)
				}
			}
			continue
		case *Link:
			// A link cannot hold another.
		case Parent:
			linkAddresses(n)
		}
		out = append(out, n)
	}
	p.SetNodes(out)
}

var (
	urlStart = regexp.MustCompile(`(?i)https?://|www\.`)
	email    = regexp.MustCompile(`[-.\w+]+@[-\w]+(?:\.[-\w]+)+`)
)

// linkMatches splits s into text and links. For each match of re, link
// returns where its address ends and what it links to, or "" for no link.
func linkMatches(s string, re *regexp.Regexp, link func(s string, start, end int) (int, string)) []Node {
	var out []Node
	done := 0 // s[:done] is in out
	for _, m := range re.FindAllStringIndex(s, -1) {
		if m[0] < done {
			continue // inside the previous link
		}
		end, url := link(s, m[0], m[1])
		if url == "" {
			continue
		}
		if m[0] > done {
			out = append(out, T(s[done:m[0]]))
		}
		out = append(out, A(url, T(s[m[0]:end])))
		done = end
	}
	if done < len(s) {
		out = append(out, T(s[done:]))
	}
	return out
}

func urlAt(s string, start, _ int) (end int, url string) {
	before, _ := utf8.DecodeLastRuneInString(s[:start])
	www := isWWW(s[start:])
	switch {
	case www && start > 0 && (before == '@' || !unicode.IsSpace(before) && !isPunct(before)):
		return start, ""
	case !www && before < utf8.RuneSelf && isASCIILetter(byte(before)):
		return start, ""
	}
	end = start + bareURL(s[start:])
	switch {
	case end == start:
		return start, ""
	case www:
		return end, "http://" + s[start:end]
	}
	return end, s[start:end]
}

func emailAt(s string, start, end int) (int, string) {
	if !isASCIILetter(s[end-1]) || start > 0 && s[start-1] == '/' {
		return start, ""
	}
	return end, "mailto:" + s[start:end]
}

// startsURL reports whether s starts like an address bareURL accepts.
func startsURL(s string) bool {
	return isWWW(s) || hasPrefixFold(s, "http://") || hasPrefixFold(s, "https://")
}

// bareURL returns the length of the address that s starts with, or 0.
// The rules are GitHub's: punctuation that ends a sentence, and a ")" without
// its "(", are not part of the address.
func bareURL(s string) int {
	host := 0
	switch {
	case isWWW(s):
	case hasPrefixFold(s, "http://"):
		host = len("http://")
	case hasPrefixFold(s, "https://"):
		host = len("https://")
	default:
		return 0
	}
	if r, _ := utf8.DecodeRuneInString(s[host:]); unicode.IsControl(r) || isPunct(r) {
		return 0
	}
	n := hostLen(s[host:])
	if n == 0 {
		return 0
	}
	return host + n + pathLen(s[host+n:])
}

// hostLen returns the length of the host name that s starts with, or 0
// when there is none, or one with "_" in its last two labels.
func hostLen(s string) int {
	s = firstRunes(s, maxHost)
	end := len(s)
	inside := 0                   // punctuation before this index does not end the address
	var underscore, previous bool // in this label, and the one before
	for i, r := range s {
		if r == '.' || r == '_' {
			if i >= inside {
				n, ends := trailingPunct(s[i:])
				if ends {
					end = i
					break
				}
				inside = i + n
			}
			if r == '_' {
				underscore = true
			} else {
				previous, underscore = underscore, false
			}
			continue
		}
		if unicode.IsSpace(r) || r != '-' && isPunct(r) {
			end = i
			break
		}
	}
	if underscore || previous {
		return 0
	}
	return end
}

// pathLen returns the length of the path, query and fragment that s
// starts with.
func pathLen(s string) int {
	opened := 0
	inside := 0 // punctuation before this index does not end the address
	for i, r := range s {
		switch {
		case unicode.IsSpace(r):
			return i
		case r == '(':
			opened++
		case r == ')' && opened > 0:
			opened--
		case i >= inside && strings.ContainsRune(trailing+"&<]", r):
			n, ends := trailingPunct(s[i:])
			if ends {
				return i
			}
			inside = i + n
		}
	}
	return len(s)
}

// trailing is the punctuation that is not part of an address at its end.
const trailing = `!"')*,.:;?_~`

// maxHost bounds how far hostLen reads: a host name has at most 253
// characters.
const maxHost = 253

func firstRunes(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// trailingPunct returns the length of the trailing punctuation and
// character references that s starts with, and whether the address ends
// there: before a space, "<" or the end.
func trailingPunct(s string) (n int, ends bool) {
	for n < len(s) {
		r, size := utf8.DecodeRuneInString(s[n:])
		switch {
		case r == '<' || unicode.IsSpace(r):
			return n, true
		case strings.ContainsRune(trailing, r):
			n += size
		case r == '&':
			_, reference := characterReference(s[n:])
			if reference == 0 {
				return n + size, false
			}
			n += reference
		case r == ']':
			n += size
			if n < len(s) && (s[n] == '(' || s[n] == '[') {
				return n, true
			}
		default:
			return n, false
		}
	}
	return n, true
}

// isWWW reports whether s starts with "www." and something after it.
func isWWW(s string) bool { return len(s) > len("www.") && hasPrefixFold(s, "www.") }

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func isPunct(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }
