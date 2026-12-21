package notion

import (
	"context"
	"regexp"
	"strings"
	"time"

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

// message makes the message of a comment in thread threadID.
func (a *Adapter) message(c *Comment, threadID string, event *WebhookEvent) *chat.Message {
	plain := richTextPlain(c.RichText)
	md := richTextMarkdown(c.RichText)
	if md == "" {
		md = plain
	}
	bot := a.BotUserID()
	isMe := c.CreatedBy.ID != "" && c.CreatedBy.ID == bot || a.recent.has(c.ID, a.now())
	botStatus := chat.NotBot
	if c.CreatedBy.Type == "bot" || isMe {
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
	m.IsMention, m.MentionChecked = a.mentions(plain, isMe)
	return m
}

// mentions decides whether a comment mentions the bot, and whether it
// decided: when it did not, the Chat looks for "@{UserName}" itself.
func (a *Adapter) mentions(plain string, isMe bool) (mention, checked bool) {
	if isMe {
		return false, true
	}
	switch a.cfg.MentionMode {
	case MentionAll:
		return true, true
	case MentionKeyword:
		for _, k := range a.keywords {
			if k.MatchString(plain) {
				return true, true
			}
		}
		return false, false
	}
	return textMentions(plain, a.UserName()) || textMentions(plain, a.BotUserID()), true
}

// textMentions reports whether text has "@name" followed by a word
// boundary, in any case.
func textMentions(text, name string) bool {
	if name == "" {
		return false
	}
	re := regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(name) + `\b`)
	return re.MatchString(text)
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
	var b strings.Builder
	for _, s := range spans {
		text := s.PlainText
		switch {
		case s.Type == "mention":
		case s.Type == "equation" && s.Equation != nil:
			text = "$" + s.Equation.Expression + "$"
		default:
			if s.Annotations.Code {
				text = "`" + text + "`"
			}
			if s.Annotations.Bold {
				text = "**" + text + "**"
			}
			if s.Annotations.Italic {
				text = "*" + text + "*"
			}
			if s.Annotations.Strikethrough {
				text = "~~" + text + "~~"
			}
			if url := s.Href; url != "" {
				text = "[" + text + "](" + url + ")"
			} else if s.Text != nil && s.Text.Link != nil && s.Text.Link.URL != "" {
				text = "[" + text + "](" + s.Text.Link.URL + ")"
			}
		}
		b.WriteString(text)
	}
	return b.String()
}

// commentMessage makes the message of a comment on page pageID.
func (a *Adapter) commentMessage(_ context.Context, c *Comment, pageID string) *chat.Message {
	return a.message(c, ThreadID{PageID: pageID, DiscussionID: c.DiscussionID}.String(), nil)
}
