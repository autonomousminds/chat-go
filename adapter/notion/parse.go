package notion

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// recentTTL is how long a comment the adapter posted counts as the bot's.
const recentTTL = 5 * time.Minute

// ParseRaw rebuilds a message from its RawMessage.
func (a *Adapter) ParseRaw(raw *RawMessage) *chat.Message {
	t := ThreadID{PageID: raw.PageID, DiscussionID: raw.Comment.DiscussionID}
	return a.message(&raw.Comment, t.String(), raw.Event)
}

// commentMessage makes the message of a comment on page pageID.
func (a *Adapter) commentMessage(c *Comment, pageID string) *chat.Message {
	return a.message(c, ThreadID{PageID: pageID, DiscussionID: c.DiscussionID}.String(), nil)
}

// message makes the message of a comment in thread threadID. event is the
// one that delivered it, or nil.
func (a *Adapter) message(c *Comment, threadID string, event *WebhookEvent) *chat.Message {
	plain := richTextPlain(c.RichText)
	md := richTextMarkdown(c.RichText)
	if md == "" {
		md = plain
	}
	bot := a.BotUserID()
	isMe := c.CreatedBy.ID != "" && c.CreatedBy.ID == bot || a.recent.has(c.ID, a.now())
	botStatus := chat.NotBot
	if c.CreatedBy.Type == "bot" || isMe || event.byBot(c.CreatedBy.ID) {
		botStatus = chat.Bot
	}
	fullName := c.CreatedBy.Name
	if fullName == "" && c.DisplayName != nil {
		fullName = strings.TrimSpace(c.DisplayName.ResolvedName)
	}
	t, _ := DecodeThreadID(threadID)
	m := &chat.Message{
		ID:        c.ID,
		ThreadID:  threadID,
		Text:      plain,
		Formatted: markdown.Parse(md),
		Raw:       &RawMessage{Comment: *c, Event: event, PageID: t.PageID},
		Author: chat.Author{
			UserID:   c.CreatedBy.ID,
			UserName: cmp.Or(c.CreatedBy.Name, c.CreatedBy.ID),
			FullName: cmp.Or(fullName, c.CreatedBy.ID),
			IsBot:    botStatus,
			IsMe:     isMe,
		},
		Metadata: chat.MessageMetadata{DateSent: c.CreatedTime},
	}
	if c.LastEditedTime.After(c.CreatedTime) {
		m.Metadata.Edited, m.Metadata.EditedAt = true, c.LastEditedTime
	}
	for _, att := range c.Attachments {
		typ := chat.AttachmentFile
		switch att.Category {
		case "image":
			typ = chat.AttachmentImage
		case "audio":
			typ = chat.AttachmentAudio
		case "video":
			typ = chat.AttachmentVideo
		}
		m.Attachments = append(m.Attachments, chat.Attachment{Type: typ, Name: att.Category, URL: att.File.URL})
	}
	m.IsMention, m.MentionChecked = a.mentions(c.RichText, isMe)
	return m
}

// mentions decides whether a comment mentions the bot, and whether it
// decided: when it did not, the Chat looks for "@{UserName}" itself.
func (a *Adapter) mentions(spans []RichText, isMe bool) (mention, checked bool) {
	if isMe {
		return false, true
	}
	plain, bot := richTextPlain(spans), a.BotUserID()
	if slices.ContainsFunc(spans, func(s RichText) bool { return s.mentions(bot) }) {
		return true, true
	}
	switch a.cfg.MentionMode {
	case MentionAll:
		return true, true
	case MentionKeyword:
		for _, k := range a.keywords {
			if matchesWord(k, plain) {
				return true, true
			}
		}
		return false, false
	}
	return textMentions(plain, a.UserName()) || textMentions(plain, bot), true
}

// mentions reports whether s is a mention of the user userID. Its text is
// the user's name in Notion, or "@Anonymous", so only the ID tells.
func (s *RichText) mentions(userID string) bool {
	var m struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	return s.Type == "mention" && json.Unmarshal(s.Mention, &m) == nil && userID != "" && m.User.ID == userID
}

// textMentions reports whether text has "@name" followed by a word
// boundary, in any case.
func textMentions(text, name string) bool {
	if name == "" {
		return false
	}
	return matchesWord(regexp.MustCompile(`(?i)@`+regexp.QuoteMeta(name)), text)
}

// matchesWord reports whether re matches text without cutting a word in
// two at either end. Unlike \b, it takes letters of every script as part of
// a word, and a match may end in punctuation, as in "c++".
func matchesWord(re *regexp.Regexp, text string) bool {
	for from := 0; from < len(text); {
		loc := re.FindStringIndex(text[from:])
		if loc == nil {
			return false
		}
		start, end := from+loc[0], from+loc[1]
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		first, size := utf8.DecodeRuneInString(text[start:])
		last, _ := utf8.DecodeLastRuneInString(text[:end])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if !(isWordRune(before) && isWordRune(first)) && !(isWordRune(last) && isWordRune(after)) {
			return true
		}
		from = start + size
	}
	return false
}

// isWordRune reports whether r is part of a word. Scripts that put no space
// between words, or join particles to them, count as separators, so that
// "@bot" is found in "@botさん".
func isWordRune(r rune) bool {
	if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar) {
		return false
	}
	return r == '_' || r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r))
}

// richTextPlain is the plain text of rich text.
func richTextPlain(spans []RichText) string {
	var b strings.Builder
	for _, s := range spans {
		b.WriteString(s.PlainText)
	}
	return b.String()
}

// richTextMarkdown is rich text as Markdown: code, bold, italic,
// strikethrough and links, and equations between dollar signs. Mentions
// are their plain text. Each line has its own markers, which Markdown does
// not match across paragraphs or list items.
func richTextMarkdown(spans []RichText) string {
	var b strings.Builder
	var line []RichText
	for _, s := range mergeSpans(spans) {
		if s.isText() {
			for {
				before, after, found := strings.Cut(s.PlainText, "\n")
				if !found {
					break
				}
				s.PlainText = before
				b.WriteString(lineMarkdown(append(line, s)) + "\n")
				line, s.PlainText = nil, after
			}
		}
		line = append(line, s)
	}
	b.WriteString(lineMarkdown(line))
	return b.String()
}

// lineMarkdown writes the spans of one line, which it may change.
//
// Neighbouring code becomes one span with the styles that all of it has,
// since the backticks between two code spans would run together. An "!"
// before a link is escaped: "![a](b)" is an image.
func lineMarkdown(line []RichText) string {
	line = mergeSpans(line)
	for i := 1; i < len(line); i++ {
		last, s := &line[i-1], &line[i]
		if !last.isText() || !s.isText() {
			continue
		}
		a, b := &last.Annotations, &s.Annotations
		switch {
		case a.Code && b.Code && s.url() == last.url():
			b.Bold, b.Italic, b.Strikethrough = a.Bold && b.Bold, a.Italic && b.Italic, a.Strikethrough && b.Strikethrough
			for j := i - 1; j >= 0 && line[j].isText() && line[j].Annotations.Code && line[j].url() == s.url(); j-- {
				line[j].Annotations = *b
			}
		case s.url() != "" && last.url() == "" && !a.Code && strings.HasSuffix(last.PlainText, "!"):
			before := strings.TrimSuffix(last.PlainText, "!")
			if withoutHardBreak(before) == before { // else it is escaped already
				last.PlainText = before + `\!`
			}
		}
	}
	return styledMarkdown(mergeSpans(line), 0, 0, 0)
}

// emphasisStyles are the styles that Markdown writes with markers around the
// text, the outermost first.
var emphasisStyles = []struct {
	marker string
	flag   func(*Annotations) *bool
}{
	{"**", func(a *Annotations) *bool { return &a.Bold }},
	{"*", func(a *Annotations) *bool { return &a.Italic }},
	{"~~", func(a *Annotations) *bool { return &a.Strikethrough }},
}

// styledMarkdown writes spans with the emphasis styles from the one at index
// style on. Neighbouring spans that share a style share its markers, since
// "**a****`b`**" is not bold. The spans stand between the characters before
// and after, 0 for none.
//
// Spans that cannot have the style beside their neighbours lose it, and are
// written again, together with neighbours that now look the same.
func styledMarkdown(spans []RichText, style int, before, after rune) string {
	if style == len(emphasisStyles) {
		var b strings.Builder
		for _, s := range spans {
			b.WriteString(s.markdown())
		}
		return b.String()
	}
	for {
		if text, ok := styleRuns(spans, style, before, after); ok {
			return text
		}
	}
}

// styleRuns is styledMarkdown for a style that is not past the last. It
// reports false when it took the style off some of spans.
func styleRuns(spans []RichText, style int, before, after rune) (text string, ok bool) {
	var b strings.Builder
	ok = true
	marker, flag := emphasisStyles[style].marker, emphasisStyles[style].flag
	for len(spans) > 0 {
		styled := *flag(&spans[0].Annotations)
		n := 1
		for n < len(spans) && *flag(&spans[n].Annotations) == styled {
			n++
		}
		prev, next := before, after
		if b.Len() > 0 {
			prev, _ = utf8.DecodeLastRuneInString(b.String())
		}
		if n < len(spans) {
			next = spans[n].firstRune(style)
		}
		run := spans[:n]
		lead, core, trail := run, []RichText(nil), []RichText(nil)
		if styled {
			lead, core, trail = splitEdges(lead, prev, next)
		}
		spans = spans[n:]
		if len(core) == 0 {
			b.WriteString(styledMarkdown(slices.Concat(lead, trail), style+1, prev, next))
			continue
		}
		if len(lead) > 0 {
			b.WriteString(styledMarkdown(lead, style+1, prev, '*'))
			prev, _ = utf8.DecodeLastRuneInString(b.String())
		}
		inside := next
		if len(trail) > 0 {
			inside = trail[0].firstRune(style + 1)
		}
		m := marker
		if m == "*" && !isLetter(prev) && !isLetter(inside) {
			m = "_" // a "*" could join the markers of bold text beside it
		}
		text := styledMarkdown(core, style+1, prev, inside)
		if isLetter(prev) && strings.HasPrefix(text, "~") || isLetter(inside) && strings.HasSuffix(text, "~") {
			// "a**~~b~~**" is not bold, and would show the markers.
			for i := range run {
				*flag(&run[i].Annotations) = false
			}
			ok = false
		}
		b.WriteString(m + text + m)
		b.WriteString(styledMarkdown(trail, style+1, '*', next))
	}
	return b.String(), ok
}

// splitEdges splits spans, which share a style and stand between the
// characters before and after, into those the markers of the style go around
// and those they cannot hold. White space at the ends stays outside, and so
// does punctuation next to a letter: "**a:**b" is not bold. A mention or an
// equation is styled only between text that is.
func splitEdges(spans []RichText, before, after rune) (lead, core, trail []RichText) {
	lead, core = splitStart(slices.Clone(spans), before)
	core, trail = splitEnd(core, after)
	return lead, core, trail
}

// splitStart splits off what the markers cannot hold at the start of core,
// which follows the character before. It changes core.
func splitStart(core []RichText, before rune) (lead, rest []RichText) {
	for len(core) > 0 {
		s := &core[0]
		if !s.isText() || s.Annotations.Code || s.url() != "" {
			if s.isText() && (!isLetter(before) || !isPunctuation(s.firstRune(len(emphasisStyles)))) {
				break
			}
			lead, core, before = append(lead, *s), core[1:], s.lastRune()
			continue
		}
		text := strings.TrimLeftFunc(s.PlainText, unicode.IsSpace)
		if text == s.PlainText && isLetter(before) {
			text = strings.TrimLeftFunc(text, func(r rune) bool { return !isLetter(r) })
		}
		if cut := s.PlainText[:len(s.PlainText)-len(text)]; cut != "" {
			outside := *s
			outside.PlainText = cut
			lead, before = append(lead, outside), 0
		}
		if s.PlainText = text; text != "" {
			break
		}
		core = core[1:]
	}
	return lead, core
}

// splitEnd splits off what the markers cannot hold at the end of core, which
// the character after follows. It changes core.
func splitEnd(core []RichText, after rune) (rest, trail []RichText) {
	for len(core) > 0 {
		s := &core[len(core)-1]
		if !s.isText() || s.Annotations.Code || s.url() != "" {
			if s.isText() && (!isLetter(after) || !isPunctuation(s.lastRune())) {
				break
			}
			trail, core, after = append(trail, *s), core[:len(core)-1], s.firstRune(len(emphasisStyles))
			continue
		}
		text := strings.TrimRightFunc(s.PlainText, unicode.IsSpace)
		if text == s.PlainText && isLetter(after) {
			text = strings.TrimRightFunc(text, func(r rune) bool { return !isLetter(r) })
		}
		if cut := s.PlainText[len(text):]; cut != "" {
			outside := *s
			outside.PlainText = cut
			trail, after = append(trail, outside), 0
		}
		if s.PlainText = text; text != "" {
			break
		}
		core = core[:len(core)-1]
	}
	slices.Reverse(trail)
	return core, trail
}

// mergeSpans joins neighbouring text spans that look the same in Markdown,
// such as those that differ in color only: "**a****b**" is not bold.
func mergeSpans(spans []RichText) []RichText {
	var out []RichText
	for _, s := range spans {
		if s.PlainText == "" && s.isText() {
			continue
		}
		if n := len(out); n > 0 && s.isText() && out[n-1].isText() && s.style() == out[n-1].style() && s.url() == out[n-1].url() {
			out[n-1].PlainText += s.PlainText
			continue
		}
		out = append(out, s)
	}
	return out
}

// isText reports whether s is text, not a mention or an equation.
func (s *RichText) isText() bool {
	return s.Type != "mention" && (s.Type != "equation" || s.Equation == nil)
}

// markdown is s as Markdown without its emphasis.
func (s *RichText) markdown() string {
	if !s.isText() {
		if s.Type == "equation" {
			return "$" + literalEscaper.Replace(s.Equation.Expression) + "$"
		}
		if strings.Contains(s.PlainText, "://") {
			return s.PlainText // a bare URL has no escapes
		}
		return literalEscaper.Replace(s.PlainText)
	}
	text, url := s.PlainText, s.url()
	if s.Annotations.Code {
		text = codeSpan(text)
	} else if url != "" {
		text = literalEscaper.Replace(text)
	}
	if url != "" {
		text = link(text, url)
	}
	return text
}

// firstRune is the character that the Markdown of s starts with, when it has
// the emphasis styles from the one at index style on.
func (s *RichText) firstRune(style int) rune {
	r, _ := utf8.DecodeRuneInString(s.markdown())
	for _, e := range emphasisStyles[style:] {
		if s.isText() && isLetter(r) && *e.flag(&s.Annotations) {
			return '*'
		}
	}
	return r
}

// lastRune is the character that the Markdown of s ends with, without its
// emphasis.
func (s *RichText) lastRune() rune {
	r, _ := utf8.DecodeLastRuneInString(s.markdown())
	return r
}

// style is the annotations of s that Markdown has.
func (s *RichText) style() Annotations {
	a := s.Annotations
	return Annotations{Bold: a.Bold, Italic: a.Italic, Strikethrough: a.Strikethrough, Code: a.Code}
}

// url is where s links to, or "".
func (s *RichText) url() string {
	if s.Href == "" && s.Text != nil && s.Text.Link != nil {
		return s.Text.Link.URL
	}
	return s.Href
}

// codeSpan writes text as inline code, between more backticks than it holds
// in a row itself.
func codeSpan(text string) string {
	fence := "`"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	if len(fence) > 1 {
		text = " " + text + " "
	}
	return fence + text + fence
}

// isPunctuation reports whether Markdown takes r for punctuation.
func isPunctuation(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

// isLetter reports whether r is neither missing, space nor punctuation.
func isLetter(r rune) bool { return r != 0 && !unicode.IsSpace(r) && !isPunctuation(r) }

// literalEscaper escapes what Markdown would read as formatting in an
// equation, a mention or the label of a link, or as the label's end.
var literalEscaper = strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "~", `\~`, "[", `\[`, "]", `\]`, "<", `\<`, "&", `\&`)

// link writes a Markdown link, with the URL between angle brackets when it
// could end the link early.
func link(text, url string) string {
	if strings.ContainsAny(url, " ()") {
		url = "<" + url + ">"
	}
	return "[" + text + "](" + url + ")"
}
