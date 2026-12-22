package discord

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/markdown"
)

// Discord's Markdown looks like the standard one but has rules of its own: a
// quote or list ends with its line, code blocks start and end anywhere, marks
// need no white space or punctuation around them, and there are no tables,
// rules, HTML or character references. So a message is read by a parser that
// follows Discord's rules, those of the simple-markdown library with changes,
// and not as standard Markdown.
//
// See https://support.discord.com/hc/en-us/articles/210298617

const (
	// maxParseLength is the longest incoming text read as Markdown; longer
	// text is kept as one plain text node.
	maxParseLength = 16 << 10
	// maxListDepth is how deep Discord nests lists.
	maxListDepth = 11
	// maxMarkDepth is how deep formatted text nests. Discord has no limit, but
	// a message of nothing but "*" would nest thousands of times.
	maxMarkDepth = 10
)

// ParseMessage reads Discord message text as a Markdown tree. In it, <@id> and
// <@!id> are @id, <#id> is #id, <@&id> is @&id, custom emoji are :name:,
// ||spoilers|| are [spoiler: text], and underlined text is strong. What
// Discord shows as it was typed is text.
func ParseMessage(text string) *markdown.Root {
	if len(text) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(text)))
	}
	return markdown.Doc(blocks(reader{}.read(lineEndings.Replace(text)))...)
}

// ToMarkdown converts Discord message text to standard Markdown, as
// ParseMessage reads it.
func ToMarkdown(text string) string {
	return strings.TrimSuffix(markdown.String(ParseMessage(text)), "\n")
}

// reader reads message text. Its fields say what is around the text.
type reader struct {
	inQuote   bool // where Discord starts no other quote
	inLink    bool // where it starts no other link
	listDepth int
	markDepth int
}

// read returns the nodes of src in order: inline nodes, and among them the
// blocks, which blocks tells apart.
func (r reader) read(src string) []markdown.Node {
	var out []markdown.Node
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			out = append(out, markdown.T(trailingSpace.ReplaceAllString(text.String(), "\n")))
			text.Reset()
		}
	}
	for i := 0; i < len(src); {
		var nodes []markdown.Node
		n := 0
		if !r.inLink && (i == 0 || src[i-1] == '\n') { // a link's label stays in the link
			nodes, n = r.block(src[i:])
		}
		if n == 0 {
			nodes, n = r.inline(src, i)
		}
		if n > 0 {
			flush()
			out = append(out, nodes...)
			i += n
			continue
		}
		shown, n := plain(src[i:])
		text.WriteString(shown)
		i += n
	}
	flush()
	return out
}

// block reads the quote, heading or list that src, the start of a line, starts
// with. It returns its nodes and length, or 0 when there is none.
func (r reader) block(src string) ([]markdown.Node, int) {
	if !r.inQuote {
		inside := r
		inside.inQuote = true
		if n := len(quoteRest.FindString(src)); n > 0 {
			return []markdown.Node{markdown.Quote(blocks(inside.read(src[n:]))...)}, len(src)
		}
		if quoted := quoteLines.FindString(src); quoted != "" {
			content := quoteMarker.ReplaceAllString(quoted, "")
			return []markdown.Node{markdown.Quote(blocks(inside.read(content))...)}, len(quoted)
		}
	}
	if m := heading.FindStringSubmatch(src); m != nil {
		content := blocks(r.read(m[2]))
		for i, n := range content {
			if p, ok := n.(*markdown.Paragraph); ok {
				content[i] = markdown.H(len(m[1]), p.Children...)
			}
		}
		return content, len(m[0])
	}
	return r.list(src)
}

// list reads the list that src starts with. It goes on for as long as lines
// are items or indented.
func (r reader) list(src string) ([]markdown.Node, int) {
	first := listItem.FindStringSubmatch(src)
	if first == nil || r.listDepth == maxListDepth {
		return nil, 0
	}
	r.listDepth++
	list := &markdown.List{Ordered: isOrdered(first[3])}
	if list.Ordered {
		list.Start, _ = strconv.Atoi(strings.TrimSuffix(first[3], ".")) // nine digits at most
	}
	end := 0
	for end < len(src) {
		m := listItem.FindStringSubmatch(src[end:])
		if m == nil || m[2] != first[2] || isOrdered(m[3]) != list.Ordered {
			break
		}
		content, n := itemContent(src[end:], len(m[1]), len(first[2]))
		list.Children = append(list.Children, &markdown.ListItem{Container: markdown.Container{Children: blocks(r.read(content))}})
		end += n
	}
	return []markdown.Node{list}, end
}

func isOrdered(marker string) bool { return strings.HasSuffix(marker, ".") }

// itemContent returns the content of the list item that src starts with, whose
// marker takes up width bytes and is indented by indent, without the
// indentation of its lines. It also returns the length of the item.
func itemContent(src string, width, indent int) (string, int) {
	var b strings.Builder
	end := 0
	for end < len(src) {
		line, _, more := strings.Cut(src[end:], "\n")
		if end == 0 {
			b.WriteString(line[width:])
		} else {
			m := listItem.FindStringSubmatch(line)
			if !strings.HasPrefix(line, " ") || m != nil && len(m[2]) == indent {
				break
			}
			b.WriteString("\n" + line[min(width, len(line)-len(strings.TrimLeft(line, " "))):])
		}
		end += len(line)
		if more {
			end++
		}
	}
	return b.String(), end
}

// inline reads the code, link, mention or formatted text that starts at i. It
// returns its nodes and length, or 0 when there is none.
func (r reader) inline(src string, i int) ([]markdown.Node, int) {
	rest := src[i:]
	one := func(n markdown.Node, size int) ([]markdown.Node, int) { return []markdown.Node{n}, size }
	switch rest[0] {
	case '`':
		if m := codeBlockSyntax.FindStringSubmatch(rest); m != nil && !r.inLink {
			return one(markdown.CodeBlock(m[2], m[1]), len(m[0]))
		}
		if code, n := codeSpan(rest); n > 0 {
			return one(markdown.C(code), n)
		}
	case '*', '_', '~':
		return r.formatted(src, i)
	case '|':
		if end := closing(rest, "||"); end > 0 {
			inside := append([]markdown.Node{markdown.T("[spoiler: ")}, r.read(rest[2:end])...)
			return append(inside, markdown.T("]")), end + 2
		}
	case '<':
		if m := bracketedLink.FindStringSubmatch(rest); m != nil && !r.inLink {
			url := m[1]
			if !strings.Contains(url, ":") {
				url = "mailto:" + url
			}
			return one(markdown.A(url, markdown.T(m[1])), len(m[0]))
		}
	case '[':
		if label, url, n := maskedLink(rest); n > 0 && !r.inLink {
			r.inLink = true
			return one(markdown.A(url, r.read(label)...), n)
		}
	case 'h', 'H':
		if n := urlLength(rest); n > 0 && !r.inLink {
			return one(markdown.A(rest[:n], markdown.T(rest[:n])), n)
		}
	}
	return nil, 0
}

// formatted reads the bold, italic, underlined or struck-through text that
// starts at i. Where it could be of two kinds, it is the longer one.
func (r reader) formatted(src string, i int) ([]markdown.Node, int) {
	if r.markDepth == maxMarkDepth {
		return nil, 0
	}
	r.markDepth++
	rest := src[i:]
	single, double := 0, closing(rest, rest[:1]+rest[:1])
	switch rest[0] {
	case '~':
		if double > 0 && !strings.HasPrefix(rest[double+2:], "_") {
			return []markdown.Node{markdown.S(r.read(rest[2:double])...)}, double + 2
		}
		return nil, 0
	case '*':
		single = closingStar(rest)
	case '_':
		if !isASCIIWord(byteBefore(src, i)) {
			single = closingUnderscore(rest)
		}
	}
	switch {
	case single > 0 && single+1 >= double+2:
		return []markdown.Node{markdown.I(r.read(rest[1:single])...)}, single + 1
	case double > 0:
		return []markdown.Node{markdown.B(r.read(rest[2:double])...)}, double + 2
	}
	return nil, 0
}

// closing returns where the marks that end what src starts with are, or 0.
// Marks of "**" or "__" end nothing before another "*" or "_".
func closing(src, marks string) int {
	if !strings.HasPrefix(src, marks) {
		return 0
	}
	for i := len(marks); i < len(src); i++ {
		if i > len(marks) && strings.HasPrefix(src[i:], marks) &&
			(marks == "||" || marks == "~~" || !strings.HasPrefix(src[i+1:], marks)) {
			return i
		}
		if src[i] == '\\' && marks[0] != '|' && marks[0] != '~' {
			i++ // it escapes the next character
		}
	}
	return 0
}

// closingStar returns where the "*" is that ends the italic text src starts
// with, or 0. "**" belongs to bold text inside, and a "*" after white space
// ends nothing.
func closingStar(src string) int {
	if len(src) < 3 || isSpace(src[1]) {
		return 0
	}
	for i := 1; i < len(src); i++ {
		switch {
		case strings.HasPrefix(src[i:], "**"):
			i++
		case src[i] == '*':
			if i == 1 || isSpace(src[i-1]) {
				return 0
			}
			return i
		case src[i] == '\\':
			i++
		}
	}
	return 0
}

// closingUnderscore returns where the "_" is that ends the italic text src
// starts with, or 0. It must not be inside a word.
func closingUnderscore(src string) int {
	for i := 1; i < len(src); i++ {
		switch {
		case strings.HasPrefix(src[i:], "__"):
			i++
		case src[i] == '_':
			if i == 1 || i+1 < len(src) && isASCIIWord(src[i+1]) {
				return 0
			}
			return i
		case src[i] == '\\':
			i++
		}
	}
	return 0
}

// codeSpan reads the code span that src starts with: it ends at the next run
// of as many backticks. It returns the code and the length of the span, or 0
// when there is none.
func codeSpan(src string) (string, int) {
	size := len(src) - len(strings.TrimLeft(src, "`"))
	for i := size; i < len(src); {
		if src[i] != '`' {
			i++
			continue
		}
		run := len(src[i:]) - len(strings.TrimLeft(src[i:], "`"))
		if run == size {
			code := strings.ReplaceAll(src[size:i], "\n", " ")
			// One space keeps a backtick apart from the marks.
			if strings.HasPrefix(strings.TrimLeft(code, " "), "`") {
				code = strings.TrimPrefix(code, " ")
			}
			if strings.HasSuffix(strings.TrimRight(code, " "), "`") {
				code = strings.TrimSuffix(code, " ")
			}
			return code, i + size
		}
		i += run
	}
	return "", 0
}

// maskedLink reads the [label](url) that src starts with, and returns its
// length, or 0 when there is none. Discord links only to web addresses.
func maskedLink(src string) (label, url string, n int) {
	if !strings.Contains(src, "](") { // spares a run of "[" the count below
		return "", "", 0
	}
	depth := 0
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
			continue
		case '[':
			depth++
		case ']':
			depth--
		}
		if depth > 0 {
			continue
		}
		label = src[1:i]
		m := linkTarget.FindStringSubmatch(src[i+1:])
		if m == nil || strings.TrimSpace(label) == "" {
			return "", "", 0
		}
		return label, m[1] + m[2], i + 1 + len(m[0])
	}
	return "", "", 0
}

// urlLength returns the length of the web address src starts with, or 0.
// Punctuation at its end is not part of it, nor is a ")" that it did not open.
func urlLength(src string) int {
	url := webAddress.FindString(src)
	for url != "" {
		last := url[len(url)-1]
		if strings.IndexByte(`.,:;"'!?]*_~|`, last) < 0 && (last != ')' || strings.Count(url, ")") <= strings.Count(url, "(")) {
			break
		}
		url = url[:len(url)-1]
	}
	if !webAddress.MatchString(url) {
		return 0
	}
	return len(url)
}

// plain returns the text that the start of src shows, which is no markup, and
// how much of src that is.
func plain(src string) (string, int) {
	switch src[0] {
	case '\\':
		if c, size := utf8.DecodeRuneInString(src[1:]); size > 0 && !unicode.IsSpace(c) && (c >= utf8.RuneSelf || !isWord(byte(c))) {
			return src[1 : 1+size], 1 + size
		}
	case '<':
		if m := token.FindStringSubmatch(src); m != nil {
			if m[3] != "" {
				return ":" + m[3] + ":", len(m[0])
			}
			return strings.TrimSuffix(m[1], "!") + m[2], len(m[0])
		}
	case '`':
		// Backticks that start no code do not start any from their middle.
		n := len(src) - len(strings.TrimLeft(src, "`"))
		return src[:n], n
	}
	if strings.HasPrefix(src, shrug) {
		return shrug, len(shrug)
	}
	return src[:1], 1
}

// escapeSyntax writes text so that ParseMessage reads it as it is.
func escapeSyntax(text string) string { return asciiPunctuation.ReplaceAllString(text, `\$0`) }

// blocks groups what read returned into the blocks of a document: a blank line
// or a block ends a paragraph, also inside formatted text.
func blocks(nodes []markdown.Node) []markdown.Node {
	var g grouper
	for _, n := range nodes {
		g.add(n)
	}
	g.endParagraph()
	return g.out
}

// grouper is the state of blocks: the blocks so far and the open paragraph.
type grouper struct{ out, line []markdown.Node }

func (g *grouper) endParagraph() {
	if line := trimEdges(g.line); len(line) > 0 {
		g.out = append(g.out, markdown.P(line...))
	}
	g.line = nil
}

func (g *grouper) add(n markdown.Node) {
	switch n := n.(type) {
	case *markdown.Text:
		for i, s := range blankLines.Split(n.Value, -1) {
			if i > 0 {
				g.endParagraph()
			}
			if s != "" {
				g.line = append(g.line, markdown.T(s))
			}
		}
	case *markdown.InlineCode:
		g.line = append(g.line, n)
	case *markdown.Strong, *markdown.Emphasis, *markdown.Delete, *markdown.Link:
		parts := blocks(markdown.Children(n))
		if len(parts) == 0 || len(parts) == 1 && !isBlock(parts[0]) {
			g.line = append(g.line, n)
			return
		}
		// Each paragraph inside is formatted on its own. The first goes on with
		// the line before it.
		for i, part := range parts {
			if i > 0 || isBlock(part) {
				g.endParagraph()
			}
			if isBlock(part) {
				g.out = append(g.out, part)
			} else {
				g.line = append(g.line, withChildren(n, markdown.Children(part)))
			}
		}
	default:
		g.endParagraph()
		g.out = append(g.out, n)
	}
}

// isBlock reports whether n, which blocks returned, is no paragraph.
func isBlock(n markdown.Node) bool {
	_, ok := n.(*markdown.Paragraph)
	return !ok
}

// withChildren returns a copy of the formatted text or link n around children.
func withChildren(n markdown.Node, children []markdown.Node) markdown.Node {
	switch n := n.(type) {
	case *markdown.Strong:
		return markdown.B(children...)
	case *markdown.Emphasis:
		return markdown.I(children...)
	case *markdown.Delete:
		return markdown.S(children...)
	case *markdown.Link:
		return markdown.A(n.URL, children...)
	}
	return n
}

// trimEdges removes the white space at the edges of a paragraph.
func trimEdges(line []markdown.Node) []markdown.Node {
	for len(line) > 0 {
		t, ok := line[0].(*markdown.Text)
		if !ok {
			break
		}
		if s := strings.TrimLeft(t.Value, " \t\n"); s != "" {
			line[0] = markdown.T(s)
			break
		}
		line = line[1:]
	}
	for len(line) > 0 {
		t, ok := line[len(line)-1].(*markdown.Text)
		if !ok {
			break
		}
		if s := strings.TrimRight(t.Value, " \t\n"); s != "" {
			line[len(line)-1] = markdown.T(s)
			break
		}
		line = line[:len(line)-1]
	}
	return line
}

// byteBefore returns the byte before i in src, or 0.
func byteBefore(src string, i int) byte {
	if i == 0 {
		return 0
	}
	return src[i-1]
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' }

// isASCIIWord reports whether c is an ASCII letter, a digit or "_".
func isASCIIWord(c byte) bool { return c == '_' || c < utf8.RuneSelf && isWord(c) }

// shrug is an emoticon that Discord shows whole, though it holds an escape.
const shrug = `¯\_(ツ)_/¯`

// lineEndings turns every line ending into "\n".
var lineEndings = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// Go's regular expressions run in linear time, so these are safe on any
// input.
var (
	asciiPunctuation = regexp.MustCompile("[!-/:-@[-`{-~]")
	quoteRest        = regexp.MustCompile(`^ *>>> `) // quotes the rest of the message
	quoteLines       = regexp.MustCompile(`^(?: *> [^\n]*(?:\n|$))+`)
	quoteMarker      = regexp.MustCompile(`(?m)^ *> `)
	heading          = regexp.MustCompile(`^(#{1,3}) +([^\n]*[^\s])[ \t]*(?:\n|$)`)
	listItem         = regexp.MustCompile(`^(( *)([-*]|\d{1,9}\.) +)[^\s]`)
	codeBlockSyntax  = regexp.MustCompile("(?i)^```(?:([a-z0-9_+\\-.#]+)\n)?\n*([^\n](?s:.*?))\n*```")
	bracketedLink    = regexp.MustCompile(`(?i)^<((?:https?|discord|steam)://[^\s<>]+|(?:mailto|tel|sms):[^\s<>]+|[\w.+\-]+@[\w\-]+(?:\.[\w\-]+)+)>`)
	linkTarget       = regexp.MustCompile(`(?i)^\([ \t]*(?:<(https?://[^\s<>]+)>|(https?://(?:[^\s()\\]|\\.|\([^\s()]*\))+))(?:[ \t]+(?:"[^"\n]*"|'[^'\n]*'))?[ \t]*\)`)
	webAddress       = regexp.MustCompile(`(?i)^https?://[^\s\p{Z}<]+`) // Discord's \s is that of JavaScript
	token            = regexp.MustCompile(`^<(?:(@[!&]?|#)(\w+)|a?:(\w+):\d+)>`)
	blankLines       = regexp.MustCompile(`\n[ \t]*\n\s*`)
	trailingSpace    = regexp.MustCompile(`[ \t]+\n`)
)
