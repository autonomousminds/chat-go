package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// The inputs and results of the tools, in the TypeScript SDK's JSON form.

type pageInput struct {
	ThreadID  string `json:"threadId"`
	ChannelID string `json:"channelId"`
	Limit     int    `json:"limit"`
	Cursor    string `json:"cursor"`
	Direction string `json:"direction"`
}

func (in pageInput) limit() int {
	if in.Limit <= 0 {
		return 20
	}
	return min(in.Limit, 100)
}

func (in pageInput) options() chat.FetchOptions {
	opts := chat.FetchOptions{Cursor: in.Cursor, Limit: in.limit(), Direction: chat.Backward}
	if in.Direction == "forward" {
		opts.Direction = chat.Forward
	}
	return opts
}

type userInput struct {
	UserID  string `json:"userId"`
	Adapter string `json:"adapter"`
}

type typingInput struct {
	ThreadID string `json:"threadId"`
	Status   string `json:"status"`
}

type postInput struct {
	ThreadID  string `json:"threadId"`
	ChannelID string `json:"channelId"`
	UserID    string `json:"userId"`
	Adapter   string `json:"adapter"`
	MessageID string `json:"messageId"`
	Message   body   `json:"message"`
}

type reactionInput struct {
	ThreadID  string `json:"threadId"`
	MessageID string `json:"messageId"`
	Emoji     string `json:"emoji"`
}

// body is a message a model writes: a string of plain text, {"markdown"}
// or {"raw"}.
type body struct {
	text, markdown, raw string
	kind                int
}

const (
	bodyText = iota
	bodyMarkdown
	bodyRaw
)

func (b *body) UnmarshalJSON(data []byte) error {
	if bytes.HasPrefix(data, []byte(`"`)) {
		b.kind = bodyText
		return json.Unmarshal(data, &b.text)
	}
	var obj struct {
		Markdown *string `json:"markdown"`
		Raw      *string `json:"raw"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	switch {
	case obj.Markdown != nil:
		b.kind, b.markdown = bodyMarkdown, *obj.Markdown
	case obj.Raw != nil:
		b.kind, b.raw = bodyRaw, *obj.Raw
	default:
		return errors.New(`message must be a string, {"markdown": ...} or {"raw": ...}`)
	}
	return nil
}

// postable returns the message to post. Markdown and raw bodies are marked
// as written by AI; a plain string is posted as it is.
func (b body) postable() chat.PostableMessage {
	switch b.kind {
	case bodyMarkdown:
		return chat.PostableMessage{Body: chat.MarkdownBody(b.markdown), AIGenerated: true}
	case bodyRaw:
		return chat.PostableMessage{Body: chat.TextBody(b.raw), AIGenerated: true}
	}
	return chat.Text(b.text)
}

type message struct {
	ID          string       `json:"id"`
	ThreadID    string       `json:"threadId"`
	Text        string       `json:"text"`
	Author      author       `json:"author"`
	DateSent    string       `json:"dateSent,omitempty"`
	Edited      bool         `json:"edited"`
	IsMention   bool         `json:"isMention"`
	Attachments []attachment `json:"attachments"`
}

type author struct {
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
	FullName string `json:"fullName"`
	// IsBot is true, false or "unknown".
	IsBot any  `json:"isBot"`
	IsMe  bool `json:"isMe,omitempty"`
}

type attachment struct {
	Type     chat.AttachmentType `json:"type"`
	Name     string              `json:"name,omitempty"`
	MIMEType string              `json:"mimeType,omitempty"`
	URL      string              `json:"url,omitempty"`
}

type page struct {
	Messages   []message `json:"messages"`
	NextCursor string    `json:"nextCursor,omitempty"`
}

type threadInfo struct {
	ID          string                 `json:"id"`
	ChannelID   string                 `json:"channelId"`
	ChannelName string                 `json:"channelName,omitempty"`
	Visibility  chat.ChannelVisibility `json:"channelVisibility,omitempty"`
	IsDM        bool                   `json:"isDM"`
}

type channelInfo struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name,omitempty"`
	IsDM        bool                   `json:"isDM"`
	MemberCount int                    `json:"memberCount,omitempty"`
	Visibility  chat.ChannelVisibility `json:"channelVisibility,omitempty"`
}

type threadSummary struct {
	ID          string  `json:"id"`
	ReplyCount  int     `json:"replyCount,omitempty"`
	LastReplyAt string  `json:"lastReplyAt,omitempty"`
	RootMessage message `json:"rootMessage"`
}

type threadList struct {
	Threads    []threadSummary `json:"threads"`
	NextCursor string          `json:"nextCursor,omitempty"`
}

type participants struct {
	Participants []author `json:"participants"`
}

type userInfo struct {
	UserID    string `json:"userId"`
	UserName  string `json:"userName"`
	FullName  string `json:"fullName"`
	Email     string `json:"email,omitempty"`
	IsBot     bool   `json:"isBot"`
	AvatarURL string `json:"avatarUrl,omitempty"`
}

type sentMessage struct {
	MessageID string `json:"messageId"`
	ThreadID  string `json:"threadId"`
}

func messagePage(p *chat.MessagePage) page {
	out := page{Messages: make([]message, 0, len(p.Messages)), NextCursor: p.NextCursor}
	for _, m := range p.Messages {
		out.Messages = append(out.Messages, project(m))
	}
	return out
}

// project returns what a model sees of a message.
func project(m *chat.Message) message {
	out := message{
		ID: m.ID, ThreadID: m.ThreadID, Text: m.Text, Author: projectAuthor(m.Author),
		Edited: m.Metadata.Edited, IsMention: m.IsMention, Attachments: []attachment{},
	}
	out.Author.IsMe = m.Author.IsMe
	if !m.Metadata.DateSent.IsZero() {
		out.DateSent = m.Metadata.DateSent.UTC().Format(time.RFC3339Nano)
	}
	for _, a := range m.Attachments {
		out.Attachments = append(out.Attachments, attachment{Type: a.Type, Name: a.Name, MIMEType: a.MIMEType, URL: a.URL})
	}
	return out
}

func projectAuthor(a chat.Author) author {
	out := author{UserID: a.UserID, UserName: a.UserName, FullName: a.FullName, IsBot: a.IsBot == chat.Bot}
	if a.IsBot == chat.BotUnknown {
		out.IsBot = "unknown"
	}
	return out
}
