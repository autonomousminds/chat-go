package discord

import (
	"regexp"
	"slices"
	"strings"

	"github.com/autonomousminds/chat-go/internal/linktext"
	"github.com/autonomousminds/chat-go/internal/mention"
	"github.com/autonomousminds/chat-go/markdown"
)

// Discord writes standard Markdown with a few extensions: <@user>,
// <#channel> and <@&role> mentions, <:name:id> custom emoji, ||spoilers||,
// and <url> or [text](<url>) for links without a preview.
//
// See https://support.discord.com/hc/en-us/articles/210298617

// maxParseLength is the longest incoming text read as Markdown; longer text
// is kept as one plain text node.
const maxParseLength = 16 << 10

// ParseMessage reads Discord message text as a Markdown tree, with
// mentions, custom emoji and spoilers written out as ToMarkdown does.
func ParseMessage(text string) *markdown.Root {
	if len(text) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(text)))
	}
	return markdown.Parse(ToMarkdown(text))
}

// ToMarkdown converts Discord's extensions to plain Markdown: <@id> and
// <@!id> become @id, <#id> becomes #id, <@&id> becomes @&id, custom emoji
// become :name:, and ||spoilers|| become [spoiler: text]. What Markdown reads
// as markup and Discord does not, such as "2." alone, is escaped. The content
// of code is kept as it is.
func ToMarkdown(text string) string {
	text, code := cutCode(lineEndings.Replace(text))
	return toMarkdown(text, code, false)
}

// toMarkdown converts text and the code that cutCode took out of it. quoted
// says that text is in a quote already, where Discord starts no other.
func toMarkdown(text string, code []string, quoted bool) string {
	if quoted {
		text = quoteRest.ReplaceAllString(text, `\$0`)
	} else if at := quoteRest.FindStringIndex(text); at != nil {
		before := strings.Count(text[:at[0]], codeMark)
		return toMarkdown(text[:at[0]], code[:before], false) + "> " +
			strings.ReplaceAll(toMarkdown(text[at[1]:], code[before:], true), "\n", "\n> ")
	}
	text = userMention.ReplaceAllString(text, "@$1")
	text = channelMention.ReplaceAllString(text, "#$1")
	text = roleMention.ReplaceAllString(text, "@&$1")
	text = customEmoji.ReplaceAllString(text, ":$1:")
	text = spoiler.ReplaceAllString(text, "[spoiler: $1]")
	text, code = fenceLines(text, code)
	pieces := strings.Split(escapeUnread(text), codeMark)
	var b strings.Builder
	b.WriteString(pieces[0])
	for i, after := range pieces[1:] {
		b.WriteString(code[i] + after)
	}
	return b.String()
}

// fenceLines gives the fences of code blocks lines of their own, which Markdown
// needs and Discord does not. What starts a line only then is escaped where
// Markdown would read it as markup.
func fenceLines(text string, code []string) (string, []string) {
	code = slices.Clone(code)
	pieces := strings.Split(text, codeMark)
	var b strings.Builder
	b.WriteString(pieces[0])
	for i, after := range pieces[1:] {
		written := b.String()
		line := written[strings.LastIndexByte(written, '\n')+1:]
		rest, _, ends := strings.Cut(after, "\n")
		ends = strings.TrimSpace(rest) == "" && (ends || i == len(code)-1)
		block, ok := fencedBlock(code[i], line, ends)
		if !ok {
			b.WriteString(codeMark + after)
			continue
		}
		code[i] = block
		newLine := "\n"
		if strings.HasPrefix(line, "> ") {
			newLine = "\n> "
		}
		if strings.Trim(line, "> \t") != "" {
			b.WriteString(newLine)
		}
		b.WriteString(codeMark)
		if !ends {
			b.WriteString(newLine)
			after = lineStart.ReplaceAllString(after, `$1$2\$3`)
		}
		b.WriteString(after)
	}
	return b.String(), code
}

// fencedBlock returns code, which follows line, the start of its line, as a
// block whose fences stand alone; ends says that nothing follows it on its last
// line. It reports false for code that is no block or that Markdown reads as is.
func fencedBlock(code, line string, ends bool) (string, bool) {
	size := len(code) - len(strings.TrimLeft(code, "`"))
	content := code[size : len(code)-size]
	first, _, block := strings.Cut(content, "\n")
	if size < 3 || !block {
		return "", false
	}
	last := content[strings.LastIndexByte(content, '\n')+1:]
	closes := strings.Trim(last, "> \t") == "" // the closing fence has its own line
	if ends && closes && last != "" && language.MatchString(first) && listMarker.MatchString(line) {
		return "", false // indented as Markdown wants it in a list item
	}
	newLine := "\n"
	if strings.HasPrefix(line, "> ") {
		newLine = "\n> "
	}
	if !language.MatchString(first) {
		content = newLine + content // the code starts beside the fence
	}
	if !closes {
		content += newLine
	}
	return code[:size] + content + code[:size], true
}

// escapeUnread escapes what Markdown reads as markup and Discord shows as
// text, line by line. It leaves indented lines as they are, which Markdown
// reads as code.
func escapeUnread(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if !indented.MatchString(line) {
			lines[i] = escapeFence(escapeUnreadLine(line))
		}
	}
	return strings.Join(lines, "\n")
}

// escapeUnreadLine escapes list markers and "#" with nothing after them,
// rules, underlined headings, "+" and "1)" lists, headings below the third
// level, link definitions, "~~~" fences, HTML and character references.
func escapeUnreadLine(line string) string {
	if markerLine.MatchString(line) {
		return marker.ReplaceAllString(line, `\$0`)
	}
	line = otherMarker.ReplaceAllString(line, `$1$2\$3`)
	var b strings.Builder
	last := 0
	for _, at := range tagOrReference.FindAllStringIndex(line, -1) {
		word := line[strings.LastIndexAny(line[:at[0]], " \t")+1 : at[0]]
		escaped := (len(word)-len(strings.TrimRight(word, `\`)))%2 == 1
		if escaped || strings.Contains(word, "://") || autolink.MatchString(line[at[0]:]) {
			continue // escaped already, part of a URL, or one in brackets
		}
		b.WriteString(line[last:at[0]] + `\`)
		last = at[0]
	}
	return b.String() + line[last:]
}

// lineEndings turns every line ending into "\n".
var lineEndings = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// escapeFence escapes the backticks that start line, if cutCode left any: they
// close no code. Markdown would read all that follows as code, and Discord shows
// them.
func escapeFence(line string) string {
	at := fence.FindStringSubmatchIndex(line)
	if at == nil {
		return line
	}
	return line[:at[2]] + strings.Repeat("\\`", at[3]-at[2]) + line[at[3]:]
}

// codeMark stands for code that cutCode took out of a text.
const codeMark = "\x00"

// cutCode returns text with a codeMark for each code span and block, and
// those, in order. As on Discord, code runs from one run of backticks to the
// next of the same length, and a backslash keeps one from starting it. A span
// ends within its paragraph, as Markdown reads it.
func cutCode(text string) (string, []string) {
	text = strings.ReplaceAll(text, codeMark, "")
	runs := backticks.FindAllStringIndex(text, -1)
	var b strings.Builder
	var code []string
	last := 0
	for i := 0; i < len(runs); i++ {
		start, size := runs[i][0], runs[i][1]-runs[i][0]
		before := text[:start]
		if (len(before)-len(strings.TrimRight(before, `\`)))%2 == 1 {
			continue
		}
		closing := slices.IndexFunc(runs[i+1:], func(r []int) bool { return r[1]-r[0] == size })
		if closing < 0 {
			continue
		}
		if size < 3 && blankLine.MatchString(text[start:runs[i+1+closing][0]]) {
			continue
		}
		i += 1 + closing
		b.WriteString(text[last:start])
		b.WriteString(codeMark)
		code = append(code, text[start:runs[i][1]])
		last = runs[i][1]
	}
	b.WriteString(text[last:])
	return b.String(), code
}

// RenderMarkdown renders a Markdown tree as Discord Markdown. Bare @name
// mentions become <@name>, and a link whose text is its URL stays a bare
// URL, since Discord shows [url](url) literally outside embeds.
func RenderMarkdown(root *markdown.Root) string {
	return markdown.RenderBlocks(root, renderer{}.node)
}

// renderMarkdownSource renders Markdown source as Discord Markdown,
// keeping links that the source wrote without a preview, as <url> or
// [text](<url>), that way.
func renderMarkdownSource(src string) string {
	r := renderer{suppressed: map[string]bool{}, suppressedMasked: map[string]bool{}}
	for _, m := range suppressedAutolink.FindAllStringSubmatch(src, -1) {
		r.suppressed[m[1]] = true
	}
	for _, m := range suppressedMaskedLink.FindAllStringSubmatch(src, -1) {
		r.suppressedMasked[m[1]] = true
	}
	return markdown.RenderBlocks(markdown.Parse(src), r.node)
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
			return escapeMarks(n.Value)
		}
		return escapeMarks(mention.ReplaceBare(n.Value, func(_, name string) string { return "<@" + name + ">" }))
	case *markdown.Strong:
		return r.wrap("**", n, &r.bold)
	case *markdown.Emphasis:
		return r.wrap("*", n, &r.italic)
	case *markdown.Delete:
		return r.wrap("~~", n, &r.strike)
	case *markdown.InlineCode:
		return strings.TrimSuffix(markdown.String(n), "\n")
	case *markdown.Code:
		return codeBlock(n.Lang, n.Value)
	case *markdown.Image:
		if r.inLink {
			return escapeMarks(n.Alt)
		}
		if n.Alt == "" {
			return n.URL
		}
		return "[" + n.Alt + "](" + linktext.Destination(n.URL) + ")"
	case *markdown.Link:
		r.inLink = true
		text := markdown.RenderChildren(n, r.node)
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
		}
		return "[" + text + "](" + linktext.Destination(n.URL) + ")"
	case *markdown.Blockquote:
		// Discord quotes only lines that start with "> ", so blank quoted
		// lines keep the space.
		return markdown.RenderBlockquote(n, r.node, "> ")
	case *markdown.List:
		return markdown.RenderList(n, r.node, markdown.ListStyle{})
	case *markdown.Break:
		return "\n"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return codeBlock("", markdown.TableASCII(n))
	}
	return markdown.RenderChildren(n, r.node)
}

// wrap renders n's children between marks, once: inside is the field of r
// that says whether they are inside such marks already.
func (r *renderer) wrap(marks string, n markdown.Node, inside *bool) string {
	if *inside {
		return markdown.RenderChildren(n, r.node)
	}
	*inside = true
	return marks + markdown.RenderChildren(n, r.node) + marks
}

// escapeMarks escapes the characters of plain text that Discord would read
// as emphasis, strikethrough, code, a heading, a quote, a list or a link:
// Markdown already read those that mark something. A link's address may be a
// node of its own after the text. Discord's own syntax, such as <@id>,
// ||spoilers|| and "-# " for small text, is kept.
func escapeMarks(text string) string {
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
			escape = escape || before != ' ' || after != ' ' // "2 * 3" marks nothing
		case '`':
			escape = true
		case '[':
			escape = opensLink(text[i:])
		case '~':
			escape = before == '~' || after == '~' || before == 0 || after == 0
		case '_':
			escape = !isWord(before) || !isWord(after) || before == '_' || after == '_'
		case '\\':
			escape = after == 0 || strings.IndexByte("*_~`\\|<>#-", after) >= 0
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

// codeBlock writes a code block. Discord ends one at the first ```, however
// long the opening fence, so a zero-width space splits those in the code.
func codeBlock(lang, code string) string {
	if strings.Contains(lang, "`") {
		lang = ""
	}
	return "```" + lang + "\n" + strings.ReplaceAll(code, "```", "``\u200b`") + "\n```"
}

// Go's regular expressions run in linear time, so these are safe on any
// input.
var (
	userMention          = regexp.MustCompile(`<@!?(\w+)>`)
	channelMention       = regexp.MustCompile(`<#(\w+)>`)
	roleMention          = regexp.MustCompile(`<@&(\w+)>`)
	backticks            = regexp.MustCompile("`+")
	listMarker           = regexp.MustCompile(`^(?:> )?[ \t]*(?:[-*]|\d+\.)[ \t]+$`)
	language             = regexp.MustCompile(`^[\w+\-.#]*$`)
	quoteRest            = regexp.MustCompile(`(?m)^>>> `) // quotes the rest of the message
	fence                = regexp.MustCompile("^(?:[ \\t>]|[-+*][ \\t]|\\d{1,9}[.)][ \\t])*(`{3,})")
	indented             = regexp.MustCompile(`^(?:> )?(?: {4}| {0,3}\t)`)
	markerLine           = regexp.MustCompile(`^(?:> )?[ \t]*(?:[-+*]|\d{1,9}[.)]|#{1,6}|=+|-+|(?:[-*_][ \t]*){3,}|~{3,}.*)[ \t]*$`)
	marker               = regexp.MustCompile(`[-+*.)#=_~]`)
	lineStart            = regexp.MustCompile(`^([ \t]*)(\d{1,9})?([.)][ \t]|(?:#{1,3}|[-*])[ \t]|>)`)
	otherMarker          = regexp.MustCompile(`^((?:> )?[ \t]*)(\d{1,9})?(\+[ \t]|\)[ \t]|#{4,6}[ \t]|\[[^\]\n]+\]:)`)
	tagOrReference       = regexp.MustCompile(`<[A-Za-z/!?]|&(?:#\d+|#[xX][0-9a-fA-F]+|\w+);`)
	autolink             = regexp.MustCompile(`^<(?:[A-Za-z][A-Za-z0-9+.\-]+:[^\s<>]*|[^\s<>@]+@[^\s<>]+)>`)
	blankLine            = regexp.MustCompile(`\n[ \t]*\n`)
	customEmoji          = regexp.MustCompile(`<a?:(\w+):\d+>`)
	customEmojiID        = regexp.MustCompile(`^<a?:(\w+:\d+)>$`)
	blockMarker          = regexp.MustCompile(`^(?:#{1,3}|>|>>>|[-*])[ \t]`)
	linkAddress          = regexp.MustCompile(`^\((?:$|<?https?://)`)
	discordToken         = regexp.MustCompile(`^<(?:[@#:/]|a:|t:|https?:)[^<>\n]*>`)
	spoiler              = regexp.MustCompile(`\|\|([^|]+)\|\|`)
	suppressedAutolink   = regexp.MustCompile(`(?i)(?:^|[^(])<(https?://[^<>\s]+)>`)
	suppressedMaskedLink = regexp.MustCompile(`(?i)\]\(<(https?://[^<>\s]+)>\)`)
)
