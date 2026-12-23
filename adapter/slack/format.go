package slack

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/emphasis"
	"github.com/autonomousminds/chat-go/internal/mention"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// Outgoing messages go to Slack as Markdown in the markdown_text field,
// which Slack renders itself. Incoming message events still carry mrkdwn
// (*bold*, <@U123>, <url|text>), which ParseMrkdwn turns into a tree.

// MrkdwnToMarkdown converts Slack mrkdwn to CommonMark: *bold* becomes
// **bold**, <@U1|name> becomes @name, <url|label> becomes [label](url), and
// Slack's &amp; &lt; &gt; escapes are decoded.
func MrkdwnToMarkdown(mrkdwn string) string {
	var md string
	if strings.Contains(mrkdwn, codeFence) {
		md = convertWithCodeFences(mrkdwn)
	} else {
		md = convertText(mrkdwn)
	}
	return Unescape(md)
}

// ParseMrkdwn parses Slack mrkdwn into a Markdown tree. Text longer than
// maxParseLength is not parsed as Markdown: it keeps its text and explicit
// links only.
func ParseMrkdwn(mrkdwn string) *markdown.Root {
	if len(mrkdwn) > maxParseLength {
		root, _ := mrkdwnFallback(mrkdwn)
		return root
	}
	return markdown.Parse(MrkdwnToMarkdown(mrkdwn))
}

// Escape escapes &, < and > the way Slack requires in message text.
func Escape(text string) string { return escaper.Replace(text) }

// Unescape decodes Slack's &lt; &gt; and &amp; escapes.
func Unescape(text string) string { return unescaper.Replace(text) }

var (
	escaper   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	unescaper = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
)

// renderMrkdwn renders a tree as Slack's legacy mrkdwn, for the surfaces
// that do not accept markdown_text: response_url payloads and some Block
// Kit text objects.
func renderMrkdwn(root *markdown.Root, emoji *chat.EmojiResolver) string {
	return emojiToSlack(markdown.RenderBlocks(plaintext.DrawTables(root, nil), new(mrkdwnRenderer).node), emoji)
}

// mrkdwnRenderer renders the nodes of a tree, in order.
type mrkdwnRenderer struct {
	// inToken is set inside a <…> token that reaches over several nodes, as
	// emphasis in its label makes it do.
	inToken bool
}

func (r *mrkdwnRenderer) node(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Paragraph:
		r.inToken = false
	case *markdown.Text:
		return linkBareMentions(r.escape(n.Value))
	case *markdown.HTML:
		return r.escape(n.Value) // Slack has no HTML, but <!here> is read as such
	case *markdown.Strong:
		return "*" + markdown.RenderChildren(n, r.node) + "*"
	case *markdown.Emphasis:
		return "_" + markdown.RenderChildren(n, r.node) + "_"
	case *markdown.Delete:
		return "~" + markdown.RenderChildren(n, r.node) + "~"
	case *markdown.InlineCode:
		return "`" + Escape(n.Value) + "`"
	case *markdown.Code:
		// mrkdwn has no language tag: it would show as the first line.
		return codeFence + "\n" + Escape(n.Value) + "\n" + codeFence
	case *markdown.Link:
		return mrkdwnLink(n.URL, markdown.RenderChildren(n, r.label))
	case *markdown.Image:
		return mrkdwnLink(n.URL, n.Alt)
	case *markdown.Blockquote:
		return markdown.RenderBlockquote(n, r.node, ">")
	case *markdown.List:
		return markdown.RenderList(n, r.node, markdown.ListStyle{Bullet: "•"})
	case *markdown.Break:
		return "\n"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return codeFence + "\n" + Escape(markdown.TableASCII(n)) + "\n" + codeFence
	}
	return markdown.RenderChildren(n, r.node)
}

// escape is Escape for text that may hold Slack's own tokens, such as <@U123>,
// which stay as they are.
func (r *mrkdwnRenderer) escape(text string) string {
	var b strings.Builder
	if r.inToken {
		end := strings.IndexAny(text, "<>\n")
		if end < 0 {
			return text
		}
		if text[end] == '>' {
			end++
		}
		b.WriteString(text[:end])
		text, r.inToken = text[end:], false
	}
	start := 0
	for _, m := range outgoingToken.FindAllStringIndex(text, -1) {
		b.WriteString(Escape(text[start:m[0]]) + text[m[0]:m[1]])
		start = m[1]
		r.inToken = text[m[1]-1] != '>'
	}
	return b.String() + Escape(text[start:])
}

// outgoingToken matches a token, or the start of one with a label up to the end
// of the text.
var outgoingToken = regexp.MustCompile(`<(?:[@#][A-Z0-9_]+|!(?:here|channel|everyone|subteam\^|date\^)|https?://|mailto:|tel:)(?:[^<>\n]*>|[^<>|\n]*\|[^<>\n]*$)`)

// label is node for the label of a link, which holds no mentions.
func (r *mrkdwnRenderer) label(n markdown.Node) string {
	if t, ok := n.(*markdown.Text); ok {
		return t.Value
	}
	return r.node(n)
}

// mrkdwnLink returns the token for a link. A < or > in the label, or a | in
// the address, would end it early.
func mrkdwnLink(url, label string) string {
	url = strings.NewReplacer("<", "%3C", ">", "%3E", "|", "%7C").Replace(url)
	if strings.TrimSpace(label) == "" {
		return "<" + url + ">"
	}
	return "<" + url + "|" + strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(label) + ">"
}

// finalize prepares text for Slack: bare @name mentions become <@name> and
// emoji placeholders become :shortcodes:.
func finalize(text string, emoji *chat.EmojiResolver) string {
	return emojiToSlack(linkBareMentions(text), emoji)
}

// finalizeMarkdown is finalize for Markdown, in which it leaves code blocks
// alone.
func finalizeMarkdown(md string, emoji *chat.EmojiResolver) string {
	return mapProse(md, func(s string) string { return finalize(s, emoji) })
}

func linkBareMentions(text string) string {
	return mention.ReplaceBare(text, func(_, name string) string { return "<@" + name + ">" })
}

func emojiToSlack(text string, emoji *chat.EmojiResolver) string {
	return chat.ReplaceEmojiPlaceholders(text, func(e chat.Emoji) string { return ":" + emoji.Slack(e) + ":" })
}

// maxParseLength is the longest incoming text parsed as Markdown, in bytes.
const maxParseLength = 16 << 10

const codeFence = "```"

var (
	labeledUserPattern    = regexp.MustCompile(`<@([A-Z0-9_]+)\|([^<>]+)>`)
	userPattern           = regexp.MustCompile(`<@([A-Z0-9_]+)\|?>`)
	labeledChannelPattern = regexp.MustCompile(`<#([A-Z0-9_]+)\|([^<>]+)>`)
	channelPattern        = regexp.MustCompile(`<#([A-Z0-9_]+)\|?>`)
	swappedLinkPattern    = regexp.MustCompile(`<([^<>|]+)\|(https?://[^|<>]+)>`)
	labeledLinkPattern    = regexp.MustCompile(`<(https?://[^|<>]+)\|([^<>]+)>`)
	bareLinkPattern       = regexp.MustCompile(`<(https?://[^<>]+)>`)
	labeledContactPattern = regexp.MustCompile(`<((?:mailto|tel):[^|<>]+)\|([^<>]+)>`)
	bareContactPattern    = regexp.MustCompile(`<((?:mailto|tel):([^|<>]+))>`)
	linkSchemePattern     = regexp.MustCompile(`^(?:https?://|mailto:|tel:)`)

	specialMentionPattern = regexp.MustCompile(`^<!(here|channel|everyone)(?:\|[^<>]*)?>$`)
	labeledGroupPattern   = regexp.MustCompile(`^<!subteam\^([A-Z0-9_]+)\|@?([^<>]+)>$`)
	groupPattern          = regexp.MustCompile(`^<!subteam\^([A-Z0-9_]+)\|?>$`)
	datePattern           = regexp.MustCompile(`^<!date\^[^|<>]*\|([^<>]+)>$`)

	blockMarkerPattern   = regexp.MustCompile("^(?:&gt;|&lt;|#{1,6}(?:[ \t\n]|$)|[-+*](?:[ \t\n]|$)|`{3,}|~{3,})")
	orderedMarkerPattern = regexp.MustCompile(`^(\d{1,9})([.)])([ \t\n]|$)`)
)

// convertTokens rewrites Slack's <…> tokens as Markdown.
func convertTokens(s string) string {
	s = nameTokens(s, escapeMarkup)
	// <label|https://…>, which some clients send, is a link written
	// backwards.
	s = swappedLinkPattern.ReplaceAllStringFunc(s, func(m string) string {
		g := swappedLinkPattern.FindStringSubmatch(m)
		if linkSchemePattern.MatchString(g[1]) {
			return m
		}
		return "<" + g[2] + "|" + g[1] + ">"
	})
	s = labeledLinkPattern.ReplaceAllStringFunc(s, func(m string) string {
		g := labeledLinkPattern.FindStringSubmatch(m)
		url, label := g[1], g[2]
		if !balanced(url, '(', ')') {
			url = escapeChars(url, `\()`)
		}
		if !balanced(label, '[', ']') {
			label = escapeChars(label, `[]`)
		}
		return "[" + label + "](" + url + ")"
	})
	s = convertBareLinks(s)
	// Slack links email addresses and phone numbers with the same token
	// shape; CommonMark would read <mailto:…|…> as a broken autolink.
	s = labeledContactPattern.ReplaceAllStringFunc(s, func(m string) string {
		g := labeledContactPattern.FindStringSubmatch(m)
		return markdownLink(g[1], g[2])
	})
	s = bareContactPattern.ReplaceAllStringFunc(s, func(m string) string {
		g := bareContactPattern.FindStringSubmatch(m)
		return markdownLink(g[1], g[2])
	})
	return s
}

// nameTokens replaces the tokens for users and channels in s with their names,
// which go through escape.
func nameTokens(s string, escape func(string) string) string {
	s = labeledUserPattern.ReplaceAllStringFunc(s, func(m string) string {
		return "@" + escape(labeledUserPattern.FindStringSubmatch(m)[2])
	})
	s = userPattern.ReplaceAllString(s, "@$1")
	s = labeledChannelPattern.ReplaceAllStringFunc(s, func(m string) string {
		g := labeledChannelPattern.FindStringSubmatch(m)
		return "#" + escape(g[2]) + " (" + g[1] + ")"
	})
	return channelPattern.ReplaceAllString(s, "#$1")
}

// convertBareLinks rewrites links without a label. Markdown links a plain
// address too, but only after a blank, and with it the text up to the next
// one, so elsewhere the address goes in angle brackets.
func convertBareLinks(s string) string {
	var b strings.Builder
	start := 0
	for _, m := range bareLinkPattern.FindAllStringSubmatchIndex(s, -1) {
		url := s[m[2]:m[3]]
		before, _ := utf8.DecodeLastRuneInString(s[:m[0]])
		after, _ := utf8.DecodeRuneInString(s[m[1]:])
		alone := (m[0] == 0 || unicode.IsSpace(before)) && (m[1] == len(s) || unicode.IsSpace(after)) &&
			!strings.ContainsAny(url[len(url)-1:], "?!.,:;*_~'\")")
		b.WriteString(s[start:m[0]])
		if alone || strings.ContainsAny(url, "| \t") || strings.Contains(url, "&lt;") || strings.Contains(url, "&gt;") {
			b.WriteString(url)
		} else {
			b.WriteString("<" + url + ">")
		}
		start = m[1]
	}
	return b.String() + s[start:]
}

// balanced reports whether each closing bracket in s has an opening one before
// it, and the other way round, as Markdown requires inside a link.
func balanced(s string, opening, closing rune) bool {
	depth := 0
	for _, r := range s {
		switch r {
		case opening:
			depth++
		case closing:
			depth--
		}
		if depth < 0 {
			return false
		}
	}
	return depth == 0
}

// escapeMarkup escapes the characters that style text in Markdown.
func escapeMarkup(s string) string { return escapeChars(s, `\[]*_~`+"`") }

func markdownLink(url, label string) string {
	return "[" + escapeMarkup(label) + "](" + escapeChars(url, `\()`) + ")"
}

func escapeChars(s, chars string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(chars, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func convertText(s string) string {
	return convertTokens(convertInlineCode(convertSpecialMentions(applyEmphasis(s))))
}

// applyEmphasis doubles the markers of Slack *bold* and ~strike~ so that
// CommonMark reads them the same way. Slack only formats when a non-space
// character sits directly inside each marker, so 2 * 3 stays literal.
// Markers inside inline code and <…> tokens are left alone.
func applyEmphasis(text string) string {
	masked := []byte(text)
	for i := 0; i < len(text); {
		c := text[i]
		if c != '`' && c != '<' {
			i++
			continue
		}
		if strings.HasPrefix(text[i:], codeFence) {
			// A paired fence was peeled off by convertWithCodeFences; an
			// unpaired one is text.
			i += len(codeFence)
			continue
		}
		var end int
		if c == '<' {
			end = angleTokenEnd(text, i)
		} else {
			end = inlineCodeEnd(text, i)
		}
		if end < 0 {
			i++
			continue
		}
		for j := i; j < end; j++ {
			masked[j] = 'x'
		}
		i = end
	}
	markers := map[int]bool{}
	emphasis.Find(string(masked), '*', `_*\`, "_*", markers)
	emphasis.Find(string(masked), '~', "~", "~", markers)
	return emphasis.Double(text, markers)
}

// convertSpecialMentions rewrites <!here>, <!channel>, <!everyone> and user
// group tokens as @names, and date tokens as their fallback text, outside
// code.
func convertSpecialMentions(s string) string {
	var b strings.Builder
	start := 0
	for i := 0; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], codeFence):
			i += len(codeFence)
			continue
		case s[i] == '`':
			if end := inlineCodeEnd(s, i); end >= 0 {
				i = end
			} else {
				i++
			}
			continue
		case s[i] != '<':
			i++
			continue
		}
		end := angleTokenEnd(s, i)
		if end < 0 {
			i++
			continue
		}
		token := s[i:end]
		token = specialMentionPattern.ReplaceAllString(token, "@$1")
		if m := labeledGroupPattern.FindStringSubmatch(token); m != nil {
			token = "@" + escapeMarkup(m[2])
		}
		token = groupPattern.ReplaceAllString(token, "@$1")
		if m := datePattern.FindStringSubmatch(token); m != nil {
			token = escapeLeadingBlockMarker(escapeMarkup(m[1]))
		}
		b.WriteString(s[start:i])
		b.WriteString(token)
		start, i = end, end
	}
	b.WriteString(s[start:])
	return b.String()
}

// convertInlineCode applies codeText to the inline code in s.
func convertInlineCode(s string) string {
	var b strings.Builder
	start := 0
	for i := 0; i < len(s); {
		end := -1
		switch {
		case strings.HasPrefix(s[i:], codeFence):
			i += len(codeFence)
			continue
		case s[i] == '<':
			end = angleTokenEnd(s, i)
		case s[i] == '`':
			if end = inlineCodeEnd(s, i); end >= 0 {
				b.WriteString(s[start:i])
				b.WriteString(codeText(s[i:end]))
				start = end
			}
		}
		i = max(i+1, end)
	}
	b.WriteString(s[start:])
	return b.String()
}

// codeText replaces the links and mentions in code with the text Slack shows
// for them. Slack links addresses in code too, but code has no links in
// Markdown.
func codeText(code string) string {
	code = nameTokens(code, func(name string) string { return name })
	return codeLinkPattern.ReplaceAllStringFunc(code, func(token string) string {
		m := codeLinkPattern.FindStringSubmatch(token)
		if m[3] != "" {
			return m[3]
		}
		if strings.HasPrefix(m[1], "http") {
			return m[1] + m[2]
		}
		return m[2]
	})
}

var codeLinkPattern = regexp.MustCompile(`<(https?://|mailto:|tel:)([^|<>]+)(?:\|([^<>]+))?>`)

// convertWithCodeFences converts mrkdwn that contains ``` fences. Slack
// treats text right after an opening fence as code, where CommonMark reads it
// as the info string, so each paired fence is moved onto its own lines. Fence
// content skips the emphasis rewrites, so code like *a survives. Unpaired
// fences, fences inside inline code or <…> tokens, and fences on quoted lines
// are text, as Slack renders them.
func convertWithCodeFences(s string) string {
	var b strings.Builder
	textStart := 0
	// movedToOwnLine is set when a closing fence splits a line: the text
	// after it starts a new line, where CommonMark would promote a block
	// marker that Slack rendered inline.
	movedToOwnLine := false
	flush := func(end int) {
		text := s[textStart:end]
		if movedToOwnLine {
			text = escapeLeadingBlockMarker(text)
			movedToOwnLine = false
		}
		b.WriteString(convertText(text))
	}
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '<':
			if end := angleTokenEnd(s, i); end >= 0 {
				i = end
			} else {
				i++
			}
			continue
		case c != '`':
			i++
			continue
		case !strings.HasPrefix(s[i:], codeFence):
			if end := inlineCodeEnd(s, i); end >= 0 {
				i = end
			} else {
				i++
			}
			continue
		}
		contentStart := i + len(codeFence)
		contentEnd := strings.Index(s[contentStart:], codeFence)
		if contentEnd < 0 || onBlockquoteLine(s, i) {
			i = contentStart
			continue
		}
		contentEnd += contentStart
		flush(i)
		if out := b.String(); out != "" && !strings.HasSuffix(out, "\n") {
			b.WriteByte('\n')
		}
		content := s[contentStart:contentEnd]
		b.WriteString(codeFence)
		if !strings.HasPrefix(content, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString(codeText(content))
		if !strings.HasSuffix(content, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString(codeFence)
		i = contentEnd + len(codeFence)
		textStart = i
		if i < len(s) && s[i] != '\n' {
			b.WriteByte('\n')
			movedToOwnLine = true
		}
	}
	flush(len(s))
	return b.String()
}

// angleTokenEnd returns the index just past the > that closes the < at i,
// or -1 when another <, a line break or the end comes first.
func angleTokenEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '>':
			return j + 1
		case '<', '\n', '\r':
			return -1
		}
	}
	return -1
}

// inlineCodeEnd returns the index just past the ` that closes the span
// opened at i, or -1. Slack code spans never cross lines.
func inlineCodeEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '`':
			return j + 1
		case '\n', '\r':
			return -1
		}
	}
	return -1
}

func onBlockquoteLine(s string, i int) bool {
	lineStart := strings.LastIndexByte(s[:i], '\n') + 1
	return strings.HasPrefix(strings.TrimLeft(s[lineStart:i], " \t\n\r\f\v"), "&gt;")
}

// escapeLeadingBlockMarker stops text that a fence moved to the start of a
// line from becoming a block construct, such as a list item or heading.
func escapeLeadingBlockMarker(text string) string {
	rest := strings.TrimLeft(text, " \t")
	prefix := ""
	if len(rest) < len(text) {
		// A single space cannot start an indented code block.
		prefix = " "
	}
	if blockMarkerPattern.MatchString(rest) || isThematicBreak(rest) {
		return prefix + `\` + rest
	}
	return prefix + orderedMarkerPattern.ReplaceAllString(rest, `$1\$2$3`)
}

// isThematicBreak reports whether the first line of s is three or more of
// -, * or _, optionally separated by spaces or tabs.
func isThematicBreak(s string) bool {
	line, _, _ := strings.Cut(s, "\n")
	if line == "" || strings.IndexByte("-*_", line[0]) < 0 {
		return false
	}
	n := 0
	for i := range len(line) {
		switch line[i] {
		case '-', '*', '_':
			n++
		case ' ', '\t':
		default:
			return false
		}
	}
	return n >= 3
}

// mrkdwnFallback renders mrkdwn as text and explicit links without parsing
// Markdown, in linear time, for text too long to parse: control tokens
// become the text ParseMrkdwn would give them, link tokens become links, and
// entities are decoded, while formatting characters stay as typed. It
// returns the tree and its plain text.
func mrkdwnFallback(mrkdwn string) (*markdown.Root, string) {
	var children []markdown.Node
	var text, pending strings.Builder
	flush := func() {
		if pending.Len() > 0 {
			v := Unescape(pending.String())
			children = append(children, markdown.T(v))
			text.WriteString(v)
			pending.Reset()
		}
	}
	start := 0
	for i := strings.IndexByte(mrkdwn, '<'); i >= 0; {
		end := angleTokenEnd(mrkdwn, i)
		if end < 0 {
			i = nextIndex(mrkdwn, '<', i+1)
			continue
		}
		if tok, ok := controlTokenText(mrkdwn[i+1 : end-1]); ok {
			pending.WriteString(mrkdwn[start:i])
			if tok.url == "" {
				pending.WriteString(tok.text)
			} else {
				flush()
				v := Unescape(tok.text)
				children = append(children, markdown.A(Unescape(tok.url), markdown.T(v)))
				text.WriteString(v)
			}
			start = end
		}
		i = nextIndex(mrkdwn, '<', end)
	}
	pending.WriteString(mrkdwn[start:])
	flush()
	if len(children) == 0 {
		children = append(children, markdown.T(""))
	}
	return markdown.Doc(markdown.P(children...)), text.String()
}

func nextIndex(s string, c byte, from int) int {
	if i := strings.IndexByte(s[from:], c); i >= 0 {
		return from + i
	}
	return -1
}

type controlToken struct {
	text string
	url  string // the link destination, if the token is a link
}

var (
	specialTokenPattern = regexp.MustCompile(`^!(here|channel|everyone)(?:\|[^<>]*)?$`)
	groupTokenPattern   = regexp.MustCompile(`^!subteam\^([A-Z0-9_]+)(?:\|@?(.+))?$`)
	namelessPattern     = regexp.MustCompile(`^(?:[@#]|!subteam\^)[A-Z0-9_]+$`)
	slackIDPattern      = regexp.MustCompile(`^[A-Z0-9_]+$`)
	webURLPattern       = regexp.MustCompile(`^https?://[^|]+$`)
	schemePattern       = regexp.MustCompile(`^(?:https?://|mailto:|tel:)`)
)

// controlTokenText returns the text ParseMrkdwn renders for the content of
// one <…> token, with the destination of a link token. It reports false for
// a token that ParseMrkdwn keeps verbatim.
func controlTokenText(token string) (controlToken, bool) {
	target, label, hasLabel := strings.Cut(token, "|")
	if scheme := schemePattern.FindString(target); scheme != "" {
		return schemeToken(token, target, label, hasLabel, len(scheme))
	}
	if m := specialTokenPattern.FindStringSubmatch(token); m != nil {
		return controlToken{text: "@" + m[1]}, true
	}
	if hasLabel && label == "" && namelessPattern.MatchString(target) {
		// Slack leaves out names it does not want to tell.
		token, hasLabel = target, false
	}
	if hasLabel && label == "" {
		return controlToken{}, false
	}
	if strings.HasPrefix(target, "!date^") && !strings.Contains(label, "|") {
		return controlToken{text: label}, true
	}
	if m := groupTokenPattern.FindStringSubmatch(token); m != nil {
		if m[2] != "" {
			return controlToken{text: "@" + m[2]}, true
		}
		return controlToken{text: "@" + m[1]}, true
	}
	if id, ok := strings.CutPrefix(target, "@"); ok && slackIDPattern.MatchString(id) {
		if !hasLabel {
			return controlToken{text: target}, true
		}
		return controlToken{text: "@" + label}, true
	}
	if id, ok := strings.CutPrefix(target, "#"); ok && slackIDPattern.MatchString(id) {
		if !hasLabel {
			return controlToken{text: target}, true
		}
		return controlToken{text: "#" + label + " (" + id + ")"}, true
	}
	if target != "" && hasLabel && webURLPattern.MatchString(label) {
		return linkToken(label, target), true
	}
	return controlToken{}, false
}

// schemeToken handles a token whose target starts with a link scheme of
// schemeLen bytes. Only a token with something after the scheme and, when it
// has a |, a label becomes a link; ParseMrkdwn autolinks the rest, which the
// fallback keeps as text.
func schemeToken(token, target, label string, hasLabel bool, schemeLen int) (controlToken, bool) {
	web := strings.HasPrefix(token, "http")
	if len(target) > schemeLen {
		switch {
		case label != "":
			return linkToken(target, label), true
		case !hasLabel && !web:
			return linkToken(target, target[schemeLen:]), true
		case !hasLabel && !strings.ContainsAny(target, " \t"):
			return controlToken{text: target, url: target}, true
		}
	}
	if web || !strings.ContainsAny(token, " \t") {
		return controlToken{text: token}, true
	}
	return controlToken{}, false
}

// linkToken is a link from url to label. A blank ends a Markdown link
// destination, so such a link stays literal text, as ParseMrkdwn leaves it.
func linkToken(url, label string) controlToken {
	if strings.ContainsAny(url, " \t") {
		return controlToken{text: "[" + label + "](" + url + ")"}
	}
	return controlToken{text: label, url: url}
}
