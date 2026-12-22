package chat

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/autonomousminds/chat-go/markdown"
)

// A Message is a chat message, received or sent.
//
// A Message is plain data: it marshals to and from the TypeScript SDK's
// serialised message JSON, so it can be queued, stored and handed to another
// process. Fields that hold functions, such as Attachment.Fetch, are not
// serialised; adapters restore them with RehydrateAttachment.
type Message struct {
	// ID is the platform's message ID.
	ID string
	// ThreadID is the ID of the thread the message belongs to, in the form
	// "<adapter>:<platform IDs>".
	ThreadID string
	// Text is the message's plain text, with all formatting removed.
	Text string
	// Formatted is the message's content as a Markdown tree.
	Formatted *markdown.Root
	// Raw is the platform's own payload, for anything the SDK does not model.
	// Adapters document its type; after a JSON round trip it is a
	// json.RawMessage.
	Raw any
	// Author is who sent the message.
	Author Author
	// Metadata holds when the message was sent and edited.
	Metadata MessageMetadata
	// Attachments are the files attached to the message.
	Attachments []Attachment
	// ReplyTo is the message this one quotes or replies to, if the platform
	// says.
	ReplyTo *Message
	// IsMention reports whether the message @-mentions the bot.
	IsMention bool
	// MentionChecked is set by adapters that decided IsMention from the
	// platform's own data. When false, the Chat also looks for "@name" in
	// Text.
	MentionChecked bool
	// Links are the URLs in the message.
	Links []LinkPreview
	// UserKey is the author's cross-platform identity, set when the Chat has
	// an identity resolver.
	UserKey string
}

// Author is the sender of a message.
type Author struct {
	UserID   string
	UserName string
	FullName string
	Email    string
	// IsBot reports whether the author is a bot, when the platform says.
	IsBot BotStatus
	// IsMe reports whether the author is this bot.
	IsMe bool
	// IsSystem reports whether the platform itself generated the message.
	IsSystem bool
}

// BotStatus says whether an author is a bot. Some platforms don't say.
type BotStatus int

// Bot statuses.
const (
	NotBot BotStatus = iota
	Bot
	BotUnknown
)

// MessageMetadata holds when a message was sent and edited.
type MessageMetadata struct {
	DateSent time.Time
	Edited   bool
	// EditedAt is zero when the message was not edited or the platform does
	// not say when.
	EditedAt time.Time
}

// AttachmentType is the kind of an attachment.
type AttachmentType string

// Attachment types.
const (
	AttachmentImage AttachmentType = "image"
	AttachmentFile  AttachmentType = "file"
	AttachmentVideo AttachmentType = "video"
	AttachmentAudio AttachmentType = "audio"
)

// An Attachment is a file attached to a message.
type Attachment struct {
	Type     AttachmentType
	URL      string
	Name     string
	MIMEType string
	// Size is in bytes; zero when unknown.
	Size          int64
	Width, Height int
	// Fetch downloads the file, handling the platform's authentication. It is
	// nil when the adapter cannot download it.
	Fetch func(ctx context.Context) (io.ReadCloser, error)
	// FetchMetadata holds the platform IDs an adapter needs to rebuild Fetch
	// after the message was serialised, such as a WhatsApp media ID.
	FetchMetadata map[string]string
}

// A LinkPreview is a link found in a message, with unfurl details when the
// platform provides them.
type LinkPreview struct {
	URL         string
	Title       string
	Description string
	ImageURL    string
	SiteName    string
	// FetchMessage loads the chat message the link points to, when it points
	// to one on the same platform. It is nil otherwise.
	FetchMessage func(ctx context.Context) (*Message, error)
}

// Markdown returns the message's content as Markdown.
func (m *Message) Markdown() string {
	if m.Formatted == nil {
		return m.Text
	}
	return markdown.String(m.Formatted)
}

// MessageFrom returns the message whose handlers are running under ctx, or
// nil when there is none. An adapter uses it to answer the right message:
// under a queueing strategy, the values of the webhook request that ctx
// descends from may belong to an earlier message.
func MessageFrom(ctx context.Context) *Message {
	m, _ := ctx.Value(messageKey{}).(*Message)
	return m
}

type messageKey struct{}

// MarshalJSON encodes m in the TypeScript SDK's SerializedMessage format.
func (m *Message) MarshalJSON() ([]byte, error) {
	return json.Marshal(toSerialized(m))
}

// UnmarshalJSON decodes the TypeScript SDK's SerializedMessage format.
func (m *Message) UnmarshalJSON(data []byte) error {
	var s serializedMessage
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	*m = *fromSerialized(&s)
	return nil
}

// MarshalJSON encodes b as the TypeScript SDK does: true, false or "unknown".
func (b BotStatus) MarshalJSON() ([]byte, error) {
	switch b {
	case Bot:
		return []byte("true"), nil
	case BotUnknown:
		return []byte(`"unknown"`), nil
	}
	return []byte("false"), nil
}

// UnmarshalJSON decodes true, false or "unknown".
func (b *BotStatus) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*b = Bot
	case `"unknown"`:
		*b = BotUnknown
	default:
		*b = NotBot
	}
	return nil
}

// serializedMessage is the TypeScript SDK's SerializedMessage.
type serializedMessage struct {
	Type        string                 `json:"_type"`
	ID          string                 `json:"id"`
	ThreadID    string                 `json:"threadId"`
	Text        string                 `json:"text"`
	Formatted   *markdown.Root         `json:"formatted"`
	Raw         json.RawMessage        `json:"raw"`
	Author      serializedAuthor       `json:"author"`
	Metadata    serializedMetadata     `json:"metadata"`
	Attachments []serializedAttachment `json:"attachments"`
	ReplyTo     *serializedMessage     `json:"replyTo,omitempty"`
	// IsMention is absent when nobody has decided it yet.
	IsMention *bool            `json:"isMention,omitempty"`
	UserKey   string           `json:"userKey,omitempty"` // not in the TypeScript SDK
	Links     []serializedLink `json:"links,omitempty"`
}

type serializedAuthor struct {
	UserID   string    `json:"userId"`
	UserName string    `json:"userName"`
	FullName string    `json:"fullName"`
	Email    string    `json:"email,omitempty"`
	IsBot    BotStatus `json:"isBot"`
	IsMe     bool      `json:"isMe"`
	IsSystem bool      `json:"isSystem,omitempty"`
}

type serializedMetadata struct {
	DateSent time.Time  `json:"dateSent"`
	Edited   bool       `json:"edited"`
	EditedAt *time.Time `json:"editedAt,omitempty"`
}

type serializedAttachment struct {
	Type          AttachmentType    `json:"type"`
	URL           string            `json:"url,omitempty"`
	Name          string            `json:"name,omitempty"`
	MIMEType      string            `json:"mimeType,omitempty"`
	Size          int64             `json:"size,omitempty"`
	Width         int               `json:"width,omitempty"`
	Height        int               `json:"height,omitempty"`
	FetchMetadata map[string]string `json:"fetchMetadata,omitempty"`
}

type serializedLink struct {
	URL         string `json:"url"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	ImageURL    string `json:"imageUrl,omitempty"`
	SiteName    string `json:"siteName,omitempty"`
}

func toSerialized(m *Message) *serializedMessage {
	s := &serializedMessage{
		Type:      "chat:Message",
		ID:        m.ID,
		ThreadID:  m.ThreadID,
		Text:      m.Text,
		Formatted: m.Formatted,
		Author: serializedAuthor{
			UserID: m.Author.UserID, UserName: m.Author.UserName, FullName: m.Author.FullName,
			Email: m.Author.Email, IsBot: m.Author.IsBot, IsMe: m.Author.IsMe, IsSystem: m.Author.IsSystem,
		},
		Metadata:    serializedMetadata{DateSent: m.Metadata.DateSent.UTC(), Edited: m.Metadata.Edited},
		Attachments: make([]serializedAttachment, 0, len(m.Attachments)),
		UserKey:     m.UserKey,
	}
	if m.IsMention || m.MentionChecked {
		s.IsMention = &m.IsMention
	}
	if s.Formatted == nil {
		s.Formatted = markdown.Doc()
	}
	if !m.Metadata.EditedAt.IsZero() {
		t := m.Metadata.EditedAt.UTC()
		s.Metadata.EditedAt = &t
	}
	switch raw := m.Raw.(type) {
	case nil:
		s.Raw = json.RawMessage("null")
	default:
		// A raw payload that cannot be encoded is dropped rather than failing
		// the whole message: it is an escape hatch, not part of the model.
		if b, err := json.Marshal(raw); err == nil {
			s.Raw = b
		} else {
			s.Raw = json.RawMessage("null")
		}
	}
	for _, a := range m.Attachments {
		s.Attachments = append(s.Attachments, serializedAttachment{
			Type: a.Type, URL: a.URL, Name: a.Name, MIMEType: a.MIMEType, Size: a.Size,
			Width: a.Width, Height: a.Height, FetchMetadata: a.FetchMetadata,
		})
	}
	for _, l := range m.Links {
		s.Links = append(s.Links, serializedLink{URL: l.URL, Title: l.Title, Description: l.Description, ImageURL: l.ImageURL, SiteName: l.SiteName})
	}
	if m.ReplyTo != nil {
		s.ReplyTo = toSerialized(m.ReplyTo)
	}
	return s
}

func fromSerialized(s *serializedMessage) *Message {
	m := &Message{
		ID:        s.ID,
		ThreadID:  s.ThreadID,
		Text:      s.Text,
		Formatted: s.Formatted,
		Author: Author{
			UserID: s.Author.UserID, UserName: s.Author.UserName, FullName: s.Author.FullName,
			Email: s.Author.Email, IsBot: s.Author.IsBot, IsMe: s.Author.IsMe, IsSystem: s.Author.IsSystem,
		},
		Metadata: MessageMetadata{DateSent: s.Metadata.DateSent, Edited: s.Metadata.Edited},
		UserKey:  s.UserKey,
	}
	if s.IsMention != nil {
		m.IsMention, m.MentionChecked = *s.IsMention, true
	}
	if len(s.Raw) > 0 && string(s.Raw) != "null" {
		m.Raw = s.Raw
	}
	if s.Metadata.EditedAt != nil {
		m.Metadata.EditedAt = *s.Metadata.EditedAt
	}
	for _, a := range s.Attachments {
		m.Attachments = append(m.Attachments, Attachment{
			Type: a.Type, URL: a.URL, Name: a.Name, MIMEType: a.MIMEType, Size: a.Size,
			Width: a.Width, Height: a.Height, FetchMetadata: a.FetchMetadata,
		})
	}
	for _, l := range s.Links {
		m.Links = append(m.Links, LinkPreview{URL: l.URL, Title: l.Title, Description: l.Description, ImageURL: l.ImageURL, SiteName: l.SiteName})
	}
	if s.ReplyTo != nil {
		m.ReplyTo = fromSerialized(s.ReplyTo)
	}
	return m
}
