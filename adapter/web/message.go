package web

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// Message is a message in the AI SDK's UIMessage shape: the Raw of the
// messages the Adapter delivers and sends.
//
// A user message keeps the parts the client sent that the protocol allows:
// text, files and the app's own data parts. Tool parts are always dropped,
// so a browser cannot forge a tool call or its approval.
type Message struct {
	ID       string          `json:"id"`
	Role     string          `json:"role"` // "user", "assistant" or "system"
	Metadata json.RawMessage `json:"metadata,omitempty"`
	Parts    []Part          `json:"parts"`
}

// Text returns the text of m's text parts, one per line.
func (m *Message) Text() string {
	var texts []string
	for _, p := range m.Parts {
		if p.Type == "text" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// Part is one part of a Message, such as text, a file or a data part.
type Part struct {
	// Type is the part's type, such as "text", "file", "reasoning" or
	// "data-card".
	Type string
	// ID identifies a data part, so that a later part with the same ID
	// replaces it.
	ID string
	// Text is the text of a text or reasoning part.
	Text string
	// Data is the payload of a data part.
	Data json.RawMessage
	// Fields holds the part's other fields as the client sent them, such
	// as a file part's url and mediaType.
	Fields map[string]json.RawMessage
}

// MarshalJSON encodes the part as one JSON object.
func (p Part) MarshalJSON() ([]byte, error) {
	obj := make(map[string]any, len(p.Fields)+4)
	for k, v := range p.Fields {
		obj[k] = v
	}
	obj["type"] = p.Type
	if p.ID != "" {
		obj["id"] = p.ID
	}
	if p.Text != "" || p.Type == "text" || p.Type == "reasoning" {
		obj["text"] = p.Text
	}
	if p.Data != nil {
		obj["data"] = p.Data
	}
	return json.Marshal(obj)
}

// UnmarshalJSON decodes a part, which must be an object with a string type.
func (p *Part) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	var part Part
	if err := json.Unmarshal(fields["type"], &part.Type); err != nil || part.Type == "" {
		return errors.New("web: a message part needs a string type")
	}
	delete(fields, "type")
	for key, dst := range map[string]*string{"id": &part.ID, "text": &part.Text} {
		if raw, ok := fields[key]; ok && json.Unmarshal(raw, dst) == nil {
			delete(fields, key)
		}
	}
	if raw, ok := fields["data"]; ok {
		part.Data = raw
		delete(fields, "data")
	}
	if len(fields) > 0 {
		part.Fields = maps.Clone(fields)
	}
	*p = part
	return nil
}

// ParseMessage turns a Message back into a chat.Message, such as one
// restored from a serialized thread. An assistant or system message is the
// bot's; a user message's author is unknown, since a Message does not
// record it, and its ThreadID is empty.
func (a *Adapter) ParseMessage(raw *Message) *chat.Message {
	author := chat.Author{UserID: "unknown", UserName: "unknown", FullName: "unknown", IsBot: chat.NotBot}
	if raw.Role != "user" {
		author = chat.Author{UserID: a.cfg.UserName, UserName: a.cfg.UserName, FullName: a.cfg.UserName, IsBot: chat.Bot, IsMe: true}
	}
	return newMessage(raw, "", author)
}

// incoming is the user's message as the Chat receives it.
func incoming(raw *Message, threadID string, u User) *chat.Message {
	name := u.Name
	if name == "" {
		name = u.ID
	}
	return newMessage(raw, threadID, chat.Author{UserID: u.ID, UserName: name, FullName: name, IsBot: chat.NotBot})
}

func newMessage(raw *Message, threadID string, author chat.Author) *chat.Message {
	text := raw.Text()
	return &chat.Message{
		ID:        raw.ID,
		ThreadID:  threadID,
		Text:      text,
		Formatted: markdown.Parse(text),
		Raw:       raw,
		Author:    author,
		Metadata:  chat.MessageMetadata{DateSent: time.Now()},
	}
}

// assistantText is the Raw of a text message the bot posted.
func assistantText(id, text string) *Message {
	return &Message{ID: id, Role: "assistant", Parts: []Part{{Type: "text", Text: text}}}
}
