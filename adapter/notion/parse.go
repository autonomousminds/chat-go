package notion

import (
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
			UserName: firstNonEmpty(c.CreatedBy.Name, c.CreatedBy.ID),
			FullName: firstNonEmpty(fullName, c.CreatedBy.ID),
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
// are their plain text.
func richTextMarkdown(spans []RichText) string {
	spans = mergeSpans(spans)
	var b strings.Builder
	for i, s := range spans {
		switch {
		case s.Type == "mention":
			b.WriteString(s.PlainText)
			continue
		case s.Type == "equation" && s.Equation != nil:
			b.WriteString("$" + s.Equation.Expression + "$")
			continue
		}
		text, url := s.PlainText, s.url()
		if s.Annotations.Code {
			text = codeSpan(text)
		}
		var before, after rune // what the emphasis is between; 0 for nothing
		if url == "" {
			before, _ = utf8.DecodeLastRuneInString(b.String())
			if b.Len() == 0 {
				before = 0
			}
			if i+1 < len(spans) && spans[i+1].plain() {
				after, _ = utf8.DecodeRuneInString(spans[i+1].PlainText)
			}
		}
		text = emphasize(text, s.Annotations, before, after)
		if url != "" {
			text = link(text, url)
		}
		b.WriteString(text)
	}
	return b.String()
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

// plain reports whether s is text without any Markdown.
func (s *RichText) plain() bool {
	return s.isText() && s.style() == Annotations{} && s.url() == ""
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

// codeSpan writes text as inline code, between two backticks when it holds
// one itself.
func codeSpan(text string) string {
	if strings.Contains(text, "`") {
		return "`` " + text + " ``"
	}
	return "`" + text + "`"
}

// emphasize puts the markers of style around text, which stands between the
// characters before and after, 0 for none. White space at its ends stays
// outside, where Markdown needs it, and so does punctuation next to a letter:
// "**a:**b" is not bold.
func emphasize(text string, style Annotations, before, after rune) string {
	var open, end string
	for _, m := range []struct {
		on     bool
		marker string
	}{{style.Bold, "**"}, {style.Italic, "*"}, {style.Strikethrough, "~~"}} {
		if m.on {
			open, end = m.marker+open, end+m.marker
		}
	}
	core := strings.TrimSpace(text)
	if open == "" || core == "" {
		return text
	}
	lead, trail, _ := strings.Cut(text, core)
	if !style.Code {
		if lead == "" && isLetter(before) {
			rest := strings.TrimLeftFunc(core, isPunctuation)
			lead, core = core[:len(core)-len(rest)], rest
		}
		if trail == "" && isLetter(after) {
			rest := strings.TrimRightFunc(core, isPunctuation)
			trail, core = core[len(rest):], rest
		}
		if core == "" {
			return text
		}
	}
	return lead + open + core + end + trail
}

// isPunctuation reports whether Markdown takes r for punctuation.
func isPunctuation(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

// isLetter reports whether r is neither missing, space nor punctuation.
func isLetter(r rune) bool { return r != 0 && !unicode.IsSpace(r) && !isPunctuation(r) }

// link writes a Markdown link, with the URL between angle brackets when it
// could end the link early.
func link(text, url string) string {
	if strings.ContainsAny(url, " ()") {
		url = "<" + url + ">"
	}
	return "[" + text + "](" + url + ")"
}
