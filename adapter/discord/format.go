package discord

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/internal/linktext"
	"github.com/autonomousminds/chat-go/internal/mention"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// Discord writes standard Markdown with a few extensions: <@user>,
// <#channel> and <@&role> mentions, <:name:id> custom emoji, ||spoilers||,
// and <url> or [text](<url>) for links without a preview.
//
// See https://support.discord.com/hc/en-us/articles/210298617

// RenderMarkdown renders a Markdown tree as Discord Markdown. Bare @name
// mentions become <@name>, and a link whose text is its URL stays a bare
// URL, since Discord shows [url](url) literally outside embeds.
func RenderMarkdown(root *markdown.Root) string {
	return markdown.RenderBlocks(plaintext.DrawTables(root, nil), renderer{}.node)
}

// renderMarkdownSource renders root, the tree of the Markdown source src, as
// Discord Markdown, keeping links that the source wrote without a preview, as <url> or
// [text](<url>), that way.
func renderMarkdownSource(src string, root *markdown.Root) string {
	r := renderer{suppressed: map[string]bool{}, suppressedMasked: map[string]bool{}}
	for _, m := range suppressedAutolink.FindAllStringSubmatch(src, -1) {
		r.suppressed[m[1]] = true
	}
	for _, m := range suppressedMaskedLink.FindAllStringSubmatch(src, -1) {
		r.suppressedMasked[m[1]] = true
	}
	return markdown.RenderBlocks(plaintext.DrawTables(root, nil), r.node)
}

// renderer renders Markdown nodes as Discord Markdown. The Markdown tree
// does not keep how a link was written, so links to the URLs in suppressed
// and suppressedMasked are drawn without a preview.
type renderer struct {
	suppressed       map[string]bool
	suppressedMasked map[string]bool

	// bold, italic and strike are set inside such text: Discord reads a
	// second pair of the same marks as the end of the first.
	bold, italic, strike bool
	// inLink is set inside a link's label, where Discord shows neither
	// mentions nor another link.
	inLink bool
}

func (r renderer) node(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Text:
		if r.inLink {
			return r.escapeMarks(n.Value)
		}
		return r.escapeMarks(mention.ReplaceBare(n.Value, func(_, name string) string { return "<@" + name + ">" }))
	case *markdown.Strong:
		return r.wrap("**", n, &r.bold)
	case *markdown.Emphasis:
		return r.wrap("*", n, &r.italic)
	case *markdown.Delete:
		return r.wrap("~~", n, &r.strike)
	case *markdown.InlineCode:
		return inlineCode(n.Value)
	case *markdown.Code:
		return codeBlock(n.Lang, n.Value)
	case *markdown.Image:
		if r.inLink {
			return r.escapeMarks(n.Alt)
		}
		switch {
		case !linkable.MatchString(n.URL):
			return r.unlinked(r.escapeMarks(n.Alt), n.URL)
		case n.Alt == "":
			return n.URL
		}
		return "[" + n.Alt + "](" + linktext.Destination(n.URL) + ")"
	case *markdown.Link:
		r.inLink = true
		text := r.children(n)
		label := markdown.PlainText(&markdown.Paragraph{Container: n.Container}) // without escapes
		if strings.TrimSpace(text) == "" {
			text, label = n.URL, n.URL
		}
		switch {
		case r.suppressedMasked[n.URL]:
			return "[" + text + "](<" + n.URL + ">)"
		case r.suppressed[n.URL]:
			return "<" + n.URL + ">"
		case label == n.URL:
			return n.URL
		case n.URL == "mailto:"+label || n.URL == "tel:"+label:
			// An address or number Markdown turned into a link.
			return text
		case !linkable.MatchString(n.URL):
			return r.unlinked(text, n.URL)
		}
		return "[" + text + "](" + linktext.Destination(n.URL) + ")"
	case *markdown.Blockquote:
		// Discord quotes only lines that start with "> ", so blank quoted
		// lines keep the space.
		return markdown.RenderBlockquote(n, r.node, "> ")
	case *markdown.List:
		return r.list(n)
	case *markdown.Break:
		return "\n"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return codeBlock("", markdown.TableASCII(n))
	}
	if len(markdown.Children(n)) == 0 {
		return markdown.Value(n) // such as HTML, shown as written
	}
	return r.children(n)
}

// unlinked writes a link that Discord would show as Markdown source, since it
// links only to web addresses: an email's, for example, is written after the
// label for people to use.
func (r renderer) unlinked(label, url string) string {
	switch {
	case url == "" || strings.HasPrefix(url, "data:"):
		return label
	case label == "":
		return r.escapeMarks(url)
	}
	return label + " (" + r.escapeMarks(url) + ")"
}

// children renders the children of n one after another. A zero-width space
// keeps the marks of two apart, which would otherwise read as other marks: in
// "*a***b**" the italic text would not end after "a".
func (r renderer) children(n markdown.Node) string {
	var parts []string
	last := byte(0)                 // of the formatted text or code before, or 0
	urls := map[int]markdown.Node{} // the links and images that are bare URLs, by part
	for _, c := range markdown.Children(n) {
		s := r.node(c)
		if s == "" {
			continue
		}
		formatted := false
		switch c := c.(type) {
		case *markdown.Strong, *markdown.Emphasis, *markdown.Delete, *markdown.InlineCode:
			formatted = true
			if s[0] == last {
				parts = append(parts, "\u200b")
			}
		case *markdown.Link:
			if s == c.URL && !r.inLink {
				urls[len(parts)] = c
			}
		case *markdown.Image:
			if s == c.URL && !r.inLink {
				urls[len(parts)] = c
			}
		}
		last = 0
		if formatted {
			last = s[len(s)-1]
		}
		parts = append(parts, s)
	}
	endURLs(parts, urls)
	return strings.Join(parts, "")
}

// endURLs ends the bare URLs among parts that would go on in what follows, as
// in "https://x.com\*": a link is written as <url>, and an image gets a space
// after it, since <url> would not show it.
func endURLs(parts []string, urls map[int]markdown.Node) {
	next := "" // what follows, up to white space
	for i, s := range slices.Backward(parts) {
		if n, ok := urls[i]; ok && urlLength(s+next) > len(s) {
			if _, isImage := n.(*markdown.Image); isImage {
				parts[i] = s + " "
			} else {
				parts[i] = "<" + s + ">"
			}
		}
		next = parts[i] + next
		if end := strings.IndexFunc(next, unicode.IsSpace); end >= 0 {
			next = next[:end]
		}
	}
}

// list renders a list. A list item of Discord's ends at a line that is not
// indented, and with it a code block that it starts with, so the lines of an
// item's first block are indented to stay in it. Later blocks follow a blank
// line, after which nothing is in the item.
func (r renderer) list(l *markdown.List) string {
	indents := map[markdown.Node]string{}
	r.indentFirstBlocks(l, "", indents)
	return markdown.RenderList(l, func(n markdown.Node) string {
		return strings.ReplaceAll(r.node(n), "\n", "\n"+indents[n])
	}, markdown.ListStyle{})
}

// indentFirstBlocks records in indents where the text of each item of l and of
// the lists in it starts, for the item's first block. l is indented by indent.
func (r renderer) indentFirstBlocks(l *markdown.List, indent string, indents map[markdown.Node]string) {
	for i, item := range l.Children {
		width := len("- ")
		if l.Ordered {
			width = len(strconv.Itoa(l.Start+i) + ". ")
		}
		column := indent + strings.Repeat(" ", width)
		li, _ := item.(*markdown.ListItem)
		blocks := slices.DeleteFunc(slices.Clone(markdown.Children(item)), r.isEmpty)
		for j, child := range blocks {
			_, isParagraph := child.(*markdown.Paragraph)
			if nested, ok := child.(*markdown.List); ok {
				r.indentFirstBlocks(nested, column, indents)
			} else if j == 0 && (isParagraph || li == nil || li.Checked == nil) { // else it follows its box
				indents[child] = column
			}
		}
	}
}

// isEmpty reports whether n is a block that shows nothing, such as the heading
// "#" or a paragraph with only an image that Discord can't load.
func (r renderer) isEmpty(n markdown.Node) bool {
	switch n := n.(type) {
	case *markdown.Paragraph, *markdown.Heading:
		return strings.TrimSpace(r.node(n)) == ""
	case markdown.Parent:
		return len(n.Nodes()) == 0
	}
	return false
}

// wrap renders n's children between marks, once: inside is the field of r
// that says whether they are inside such marks already.
func (r *renderer) wrap(marks string, n markdown.Node, inside *bool) string {
	if *inside {
		return r.children(n)
	}
	*inside = true
	text := r.children(n)
	if text == "" {
		return "" // Discord shows marks around nothing
	}
	return marks + text + marks
}

// escapeMarks escapes the characters of plain text that Discord would read
// as emphasis, strikethrough, code, a heading, a quote, a list or a link:
// Markdown already read those that mark something. A link's address may be a
// node of its own after the text. Discord's own syntax, such as <@id>,
// ||spoilers|| and "-# " for small text, is kept.
func (r renderer) escapeMarks(text string) string {
	if !strings.ContainsAny(text, "*_~`\\#>-[") {
		return text
	}
	at := func(i int) byte { // the byte at i, or 0 outside text, where marks may follow
		if i < 0 || i >= len(text) {
			return 0
		}
		return text[i]
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c, before, after := text[i], at(i-1), at(i+1)
		escape := (i == 0 || before == '\n') && blockMarker.MatchString(text[i:])
		switch c {
		case '<':
			token := discordToken.FindString(text[i:])
			if token != "" {
				b.WriteString(token)
				i += len(token) - 1
				continue
			}
		case '*':
			// "2 * 3" marks nothing, but keeps italic text around it from ending.
			escape = escape || r.italic || before != ' ' || after != ' '
		case '`':
			escape = true
		case '[':
			escape = opensLink(text[i:])
		case '~':
			escape = before == '~' || after == '~' || before == 0 || after == 0
		case '_':
			escape = !isWord(before) || !isWord(after) || before == '_' || after == '_'
		case '\\':
			// Discord hides one before anything but a letter, a digit or space.
			escape = after == 0 || !isSpace(after) && (after >= utf8.RuneSelf || !isWord(after))
		}
		if escape {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// opensLink reports whether Discord could read text, which starts with "[",
// as a link. When text ends before the bracket is closed, formatted text and
// the rest of a link may follow.
func opensLink(text string) bool {
	depth := 0
	for i := range len(text) {
		switch text[i] {
		case '[':
			depth++
		case ']':
			depth--
		}
		if depth == 0 {
			return linkAddress.MatchString(text[i+1:])
		}
	}
	return true
}

// isWord reports whether c is a letter, a digit or part of a character
// outside ASCII, next to which "_" does not mark emphasis.
func isWord(c byte) bool {
	return c >= 0x80 || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// inlineCode writes a code span. Discord takes three backticks or more for the
// start of a code block, so its marks are one or two, whichever the code has no
// run of; one that has both gets a zero-width space in its runs of two.
func inlineCode(code string) string {
	marks := "`"
	runs := backticks.FindAllString(code, -1)
	if slices.Contains(runs, marks) {
		marks = "``"
		code = backticks.ReplaceAllStringFunc(code, func(run string) string {
			if run == marks {
				return "`\u200b`"
			}
			return run
		})
	}
	if strings.HasPrefix(code, "`") || strings.HasSuffix(code, "`") {
		code = " " + code + " "
	}
	return marks + code + marks
}

// codeBlock writes a code block. Discord ends one at the first ```, however
// long the opening fence, so a zero-width space splits those in the code. It
// shows a language with other characters than those of a name, as in
// "python:main.py", as the first line of the code, so only the name is kept. A
// block without code would show its fences.
func codeBlock(lang, code string) string {
	if strings.Trim(code, "\n") == "" {
		code = "\u200b"
	}
	for strings.Contains(code, "```") { // again for a run of five
		code = strings.ReplaceAll(code, "```", "``\u200b`")
	}
	return "```" + languageName.FindString(lang) + "\n" + code + "\n```"
}

// Go's regular expressions run in linear time, so these are safe on any
// input.
var (
	customEmojiID        = regexp.MustCompile(`^<a?:(\w+:\d+)>$`)
	backticks            = regexp.MustCompile("`+")
	languageName         = regexp.MustCompile(`(?i)^[a-z0-9_+\-.#]*`)
	blockMarker          = regexp.MustCompile(`^(?:#{1,3}|>|>>>|[-*])[ \t]`)
	linkable             = regexp.MustCompile(`(?i)^(?:https?|discord|steam)://`)
	linkAddress          = regexp.MustCompile(`^\((?:$|<?https?://)`)
	discordToken         = regexp.MustCompile(`^<(?:[@#:/]|a:|t:|https?:)[^<>\n]*>`)
	suppressedAutolink   = regexp.MustCompile(`(?i)(?:^|[^(])<(https?://[^<>\s]+)>`)
	suppressedMaskedLink = regexp.MustCompile(`(?i)\]\(<(https?://[^<>\s]+)>\)`)
)
