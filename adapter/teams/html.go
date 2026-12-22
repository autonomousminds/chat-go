package teams

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/internal/codefence"
	"github.com/autonomousminds/chat-go/markdown"
)

// htmlToMarkdown converts a message's HTML to Markdown. A tag that is never
// closed, or never opened, is dropped and its content kept, and so is
// formatting that Markdown can't express where it stands: its markers would
// show as text.
func htmlToMarkdown(html string) string {
	html = cellBoundary.ReplaceAllString(html, "$1 $2")
	c := &htmlConverter{open: make([]element, 1)}
	for html != "" {
		loc := anyTag.FindStringIndex(html)
		if loc == nil {
			c.text(html)
			break
		}
		c.text(html[:loc[0]])
		tag := html[loc[0]:loc[1]]
		html = html[loc[1]:]
		kind := elementKind(tag)
		if kind != kindPre && blockStartTag.MatchString(tag) && !c.inside(kindCode, kindPre) && c.last() != nil && c.before() != '\n' {
			c.write("\n")
		}
		switch {
		case kind != "" && strings.HasPrefix(tag, "</"):
			c.end(kind, html)
		case kind != "":
			c.start(kind, tag)
		}
		if kind == kindPre || !blockEndTag.MatchString(tag) {
			continue
		}
		if gap := paragraphGap.FindString(html); gap != "" && strings.HasPrefix(strings.ToLower(tag), "</p") {
			c.write("\n\n")
			html = html[len(gap):]
			continue
		}
		c.write("\n")
		html = strings.TrimPrefix(html, "\n")
	}
	for len(c.open) > 1 {
		c.write(c.pop().content())
	}
	return strings.Trim(c.open[0].content(), "\n")
}

// htmlConverter holds the elements that are open, innermost last. The first
// stands for the message itself.
type htmlConverter struct {
	open []element
}

// element is an open element and the Markdown of its content so far.
type element struct {
	kind string
	href string // of a link
	text []byte
	// marked is the marker that text ends with, when the last thing written
	// was formatted text.
	marked string
}

func (e element) content() string { return string(e.text) }

// Kinds of element. The kind of formatted text is its Markdown marker.
const (
	kindBold   = "**"
	kindItalic = "_"
	kindStrike = "~~"
	kindLink   = "a"
	kindAt     = "at"
	kindCode   = "code"
	kindPre    = "pre"
)

var elementKinds = map[string]string{
	"b": kindBold, "strong": kindBold,
	"i": kindItalic, "em": kindItalic,
	"s": kindStrike, "strike": kindStrike, "del": kindStrike,
	"a": kindLink, "at": kindAt,
	"code": kindCode, "pre": kindPre,
}

// maxDepth is how many elements can be open; more are ignored.
const maxDepth = 32

func (c *htmlConverter) start(kind, tag string) {
	if len(c.open) >= maxDepth || strings.HasSuffix(tag, "/>") || c.inside(kindCode, kindPre, kind) {
		return
	}
	e := element{kind: kind}
	if m := hrefAttribute.FindStringSubmatch(tag); kind == kindLink && m != nil {
		e.href = strings.TrimSpace(decodeEntities(m[1]+m[2], true))
	}
	c.open = append(c.open, e)
}

// end closes the innermost element of a kind, with any left open inside it.
// rest is the HTML after it.
func (c *htmlConverter) end(kind, rest string) {
	at := len(c.open) - 1
	for at > 0 && c.open[at].kind != kind {
		at--
	}
	if at == 0 {
		return
	}
	for len(c.open)-1 > at {
		c.write(c.pop().content())
	}
	e := c.pop()
	content := e.content()
	switch {
	case strings.TrimSpace(content) == "":
		c.write(content)
	case kind == kindPre, kind == kindCode && strings.Contains(content, "\n"):
		c.codeBlock(content)
	case kind == kindCode:
		c.write(strings.TrimSuffix(markdown.String(&markdown.InlineCode{Value: content}), "\n"))
	case isBlock(content):
		c.write(content)
	case kind == kindAt:
		c.write("@" + content)
	case kind == kindLink:
		c.link(content, e.href)
	default:
		c.format(content, kind, rest)
	}
}

// codeBlock writes a code block. As in HTML, a line break right after the
// opening tag is not part of the code.
func (c *htmlConverter) codeBlock(code string) {
	if before := c.before(); before != 0 && before != '\n' {
		c.write("\n")
	}
	c.write(strings.TrimSuffix(markdown.String(&markdown.Code{Value: strings.TrimPrefix(code, "\n")}), "\n") + "\n")
}

func (c *htmlConverter) link(label, url string) {
	if url == "" {
		c.write(label)
		return
	}
	if strings.ContainsAny(url, " ()<>\n") {
		url = "<" + strings.NewReplacer("<", "%3C", ">", "%3E", "\n", "").Replace(url) + ">"
	}
	if e := c.last(); e != nil && e.text[len(e.text)-1] == '!' {
		e.text = append(e.text[:len(e.text)-1], `\!`...) // or it would be an image
	}
	c.write("[" + label + "](" + url + ")")
}

// format writes content between markers, if Markdown reads them as such
// here. White space at either end goes outside.
func (c *htmlConverter) format(content, marker, rest string) {
	m := outerSpace.FindStringSubmatch(content)
	leading, core, trailing := m[1], m[2], m[3]
	if core == "" {
		c.write(content)
		return
	}
	before, after := ' ', ' '
	if leading == "" {
		before = c.before()
	}
	if trailing == "" {
		after = firstRune(rest)
	}
	parent := &c.open[len(c.open)-1]
	first, _ := utf8.DecodeRuneInString(core)
	last, _ := utf8.DecodeLastRuneInString(core)
	if leading == "" && parent.marked == marker && isWord(first) && (isWord(last) || !isWord(after)) {
		// It goes on from text of the same format.
		parent.text = parent.text[:len(parent.text)-len(marker)]
		c.write(core + marker)
		parent.marked = marker
		c.write(trailing)
		return
	}
	written := marker
	if marker == kindItalic && (isWord(before) || isWord(after)) {
		written = "*" // "_" does nothing inside a word
	}
	if written[0] == '*' {
		// Markers next to each other count as one.
		first, _ = utf8.DecodeRuneInString(strings.TrimLeft(core, "*"))
		last, _ = utf8.DecodeLastRuneInString(strings.TrimRight(core, "*"))
	}
	if before == rune(written[0]) || marker != kindBold && after == rune(written[0]) || isWord(before) && !isWord(first) || isWord(after) && !isWord(last) {
		c.write(content)
		return
	}
	c.write(leading + written + core + written)
	if written == marker {
		parent.marked = marker
	}
	c.write(trailing)
}

// text writes text of the message, which is HTML without tags.
func (c *htmlConverter) text(html string) {
	if c.inside(kindCode, kindPre) {
		// Teams indents code with no-break spaces.
		c.write(strings.ReplaceAll(decodeEntities(html, true), "\u00a0", " "))
		return
	}
	s := codefence.MapText(html, func(s string) string {
		s = codefence.MapURLs(s, func(url string) string { return url }, func(s string) string {
			// "&amp;lt;" is the text "&lt;", which Markdown would decode again.
			return escapedEntity.ReplaceAllString(codefence.EscapeBackslashes(s), `\&amp;$1`)
		})
		return decodeEntities(s, false)
	}, func(s string) string { return decodeEntities(s, false) })
	if c.inside(kindLink) {
		s = brackets.Replace(s)
	}
	c.write(s)
}

// write adds Markdown to the innermost open element. Code next to code gets
// a space between, or their backticks would run together.
func (c *htmlConverter) write(s string) {
	if s == "" {
		return
	}
	if s[0] == '`' && c.before() == '`' {
		s = " " + s
	}
	e := &c.open[len(c.open)-1]
	e.text, e.marked = append(e.text, s...), ""
}

func (c *htmlConverter) pop() element {
	e := c.open[len(c.open)-1]
	c.open = c.open[:len(c.open)-1]
	return e
}

func (c *htmlConverter) inside(kinds ...string) bool {
	for _, e := range c.open {
		for _, k := range kinds {
			if e.kind == k {
				return true
			}
		}
	}
	return false
}

// before returns the character that what is written next follows, or 0 at
// the start of the message.
func (c *htmlConverter) before() rune {
	e := c.last()
	if e == nil {
		return 0
	}
	r, _ := utf8.DecodeLastRune(e.text)
	return r
}

// last returns the element whose text what is written next follows, or nil
// at the start of the message.
func (c *htmlConverter) last() *element {
	for i := len(c.open) - 1; i >= 0; i-- {
		if e := &c.open[i]; len(e.text) > 0 {
			return e
		}
	}
	return nil
}

// firstRune returns the character that the Markdown of html starts with, as
// far as it matters next to a marker, or 0 when there is none.
func firstRune(html string) rune {
	for range maxDepth {
		loc := anyTag.FindStringIndex(html)
		if loc == nil || loc[0] > 0 {
			r, _ := utf8.DecodeRuneInString(html)
			if html == "" {
				return 0
			}
			return r
		}
		tag := html[:loc[1]]
		if blockEndTag.MatchString(tag) {
			return '\n'
		}
		html = html[loc[1]:]
	}
	return 'x' // no telling, so the worst
}

// isBlock reports whether Markdown holds more than one paragraph's text.
func isBlock(s string) bool { return strings.Contains(s, "```") || blankLine.MatchString(s) }

// isWord reports whether r is neither white space nor punctuation, nor the
// 0 of an end of the text.
func isWord(r rune) bool {
	return r != 0 && !unicode.IsSpace(r) && !unicode.IsPunct(r) && !unicode.IsSymbol(r)
}

// elementKind returns the kind of element a tag starts or ends, or "".
func elementKind(tag string) string {
	m := tagName.FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	return elementKinds[strings.ToLower(m[1])]
}

var brackets = strings.NewReplacer("[", `\[`, "]", `\]`)

var (
	tagName = regexp.MustCompile(`^</?([A-Za-z][A-Za-z0-9]*)`)
	// escapedEntity matches an entity that is itself text.
	escapedEntity = regexp.MustCompile(`&amp;((?:#[0-9]+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);)`)
	// outerSpace splits text from the white space around it.
	outerSpace    = regexp.MustCompile(`(?s)^((?:\s|\x{a0}|&nbsp;)*)(.*?)((?:\s|\x{a0}|&nbsp;)*)$`)
	hrefAttribute = regexp.MustCompile(`(?i)\shref=(?:"([^"]*)"|'([^']*)')`)
	blankLine     = regexp.MustCompile(`\n\s*\n`)
	// paragraphGap is what separates the end of a paragraph from the text of
	// the next.
	paragraphGap = regexp.MustCompile(`(?i)^\s*<p(?:\s[^>]*)?>`)
)
