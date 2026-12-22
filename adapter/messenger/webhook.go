package messenger

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/markdown"
)

// maxRequestSize caps the size of a webhook body.
const maxRequestSize = 4 << 20

// maxAttachmentSize caps an attachment download: 25 MB, Messenger's
// largest file.
const maxAttachmentSize = 25 << 20

// ServeHTTP receives the Page's webhooks. It answers the GET Meta sends to
// subscribe the webhook, checks the signature of every POST, and hands
// messages, button presses and reactions to the Chat. Echoes of the Page's
// own messages, deliveries and reads are acknowledged and dropped.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		challenge, ok := meta.Challenge(r.URL.Query(), a.cfg.VerifyToken)
		if !ok {
			host.Logger().WarnContext(ctx, "messenger: webhook verification failed", "mode", r.URL.Query().Get("hub.mode"))
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, challenge) // the status is sent; a failed write has no one to tell
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestSize))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !meta.VerifySignature(body, r.Header.Get("X-Hub-Signature-256"), a.cfg.AppSecret) {
		host.Logger().WarnContext(ctx, "messenger: rejected webhook", "error", chat.ErrUnauthorized)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var payload Webhook
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if payload.Object != "page" {
		http.Error(w, "not a page subscription", http.StatusNotFound)
		return
	}
	var failed error
	for _, entry := range payload.Entry {
		for i := range entry.Messaging {
			failed = errors.Join(failed, a.dispatch(ctx, host, &entry.Messaging[i]))
		}
	}
	if failed != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "EVENT_RECEIVED") // the status is sent; a failed write has no one to tell
}

// dispatch hands one messaging event to the Chat.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, e *Event) error {
	threadID := ThreadID{PSID: e.Sender.ID}
	if threadID.validate() != nil {
		host.Logger().WarnContext(ctx, "messenger: event without a valid sender", "sender", e.Sender.ID)
		return nil //nolint:nilerr // sent again, it would be the same
	}
	user := chat.Author{UserID: e.Sender.ID, UserName: e.Sender.ID, FullName: e.Sender.ID}
	switch {
	case e.Message != nil && !e.Message.IsEcho:
		return host.ProcessMessage(ctx, a, threadID.String(), a.parseMessage(e, threadID.String()))
	case e.Postback != nil:
		actionID, value, _ := callback.Decode(e.Postback.Payload, "messenger_callback")
		messageID := e.Postback.MID
		if messageID == "" {
			messageID = "postback:" + strconv.FormatInt(e.Timestamp, 10)
		}
		return host.ProcessAction(ctx, chat.ActionEvent{
			Adapter: a, ThreadID: threadID.String(), MessageID: messageID,
			ActionID: actionID, Value: value, User: user, Raw: e, DeliveryID: deliveryID(e, messageID, actionID, value),
		})
	case e.Reaction != nil:
		raw := e.Reaction.Emoji
		if raw == "" {
			raw = e.Reaction.Reaction
		}
		return host.ProcessReaction(ctx, chat.ReactionEvent{
			Adapter:    a,
			ThreadID:   threadID.String(),
			MessageID:  e.Reaction.MID,
			Emoji:      a.emoji.FromUnicode(raw),
			RawEmoji:   raw,
			Added:      e.Reaction.Action == "react",
			User:       user,
			Raw:        e,
			DeliveryID: deliveryID(e, e.Reaction.MID, e.Reaction.Action, raw),
		})
	}
	return nil
}

// deliveryID identifies an event in Meta's redeliveries of it. Events have no
// ID of their own, but keep their time and content.
func deliveryID(e *Event, parts ...string) string {
	return strings.Join(append(parts, e.Sender.ID, strconv.FormatInt(e.Timestamp, 10)), ":")
}

// parseMessage converts a message from a person to a chat.Message. Every
// message to the Page is addressed to the bot, so it is a mention.
func (a *Adapter) parseMessage(e *Event, threadID string) *chat.Message {
	text := e.Message.Text
	return &chat.Message{
		ID:             e.Message.MID,
		ThreadID:       threadID,
		Text:           text,
		Formatted:      markdown.Parse(text),
		Raw:            e,
		Author:         chat.Author{UserID: e.Sender.ID, UserName: e.Sender.ID, FullName: e.Sender.ID},
		Attachments:    a.attachments(e.Message.Attachments),
		IsMention:      true,
		MentionChecked: true,
		Metadata:       chat.MessageMetadata{DateSent: time.UnixMilli(e.Timestamp).UTC()},
	}
}

// attachments converts the attachments that have a URL. Their files are on
// Meta's CDN, at URLs that need no token.
func (a *Adapter) attachments(in []Attachment) []chat.Attachment {
	var out []chat.Attachment
	for _, att := range in {
		if att.Payload.URL == "" {
			continue
		}
		out = append(out, a.RehydrateAttachment(chat.Attachment{Type: attachmentType(att.Type), URL: att.Payload.URL}))
	}
	return out
}

// RehydrateAttachment restores the download of an attachment read back from
// the state store. Only Meta's CDN hosts are trusted.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	if att.URL == "" {
		return att
	}
	u := att.URL
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) {
		return a.graph.Download(ctx, "download attachment", u, false, maxAttachmentSize)
	}
	return att
}

func attachmentType(t string) chat.AttachmentType {
	switch t {
	case "image", "sticker":
		return chat.AttachmentImage
	case "video":
		return chat.AttachmentVideo
	case "audio":
		return chat.AttachmentAudio
	}
	return chat.AttachmentFile
}

// Webhook is the body of a Messenger webhook.
//
// See https://developers.facebook.com/docs/messenger-platform/webhooks
type Webhook struct {
	Object string  `json:"object"`
	Entry  []Entry `json:"entry"`
}

// Entry is the events of one Page in a webhook.
type Entry struct {
	ID        string  `json:"id"`
	Time      int64   `json:"time"`
	Messaging []Event `json:"messaging"`
}

// Event is one messaging event: a message, an echo of the Page's own
// message, a postback, a reaction, a delivery or a read.
type Event struct {
	Sender    Party `json:"sender"`
	Recipient Party `json:"recipient"`
	// Timestamp is in Unix milliseconds.
	Timestamp int64     `json:"timestamp"`
	Message   *Message  `json:"message,omitempty"`
	Postback  *Postback `json:"postback,omitempty"`
	Reaction  *Reaction `json:"reaction,omitempty"`
	Delivery  *struct {
		MIDs      []string `json:"mids,omitempty"`
		Watermark int64    `json:"watermark"`
	} `json:"delivery,omitempty"`
	Read *struct {
		Watermark int64 `json:"watermark"`
	} `json:"read,omitempty"`
}

// Party is the sender or recipient of an event.
type Party struct {
	ID string `json:"id"`
}

// Message is a message in an event.
type Message struct {
	MID         string       `json:"mid"`
	Text        string       `json:"text,omitempty"`
	IsEcho      bool         `json:"is_echo,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	QuickReply  *struct {
		Payload string `json:"payload"`
	} `json:"quick_reply,omitempty"`
}

// Attachment is a file, sticker or location in a message.
type Attachment struct {
	// Type is "image", "sticker", "video", "audio", "file", "fallback" or
	// "location".
	Type    string `json:"type"`
	Payload struct {
		URL       string `json:"url,omitempty"`
		StickerID int64  `json:"sticker_id,omitempty"`
	} `json:"payload"`
}

// Postback is the press of a postback button.
type Postback struct {
	MID     string `json:"mid,omitempty"`
	Title   string `json:"title"`
	Payload string `json:"payload"`
}

// Reaction is a reaction added to or removed from a message.
type Reaction struct {
	MID string `json:"mid"`
	// Action is "react" or "unreact".
	Action   string `json:"action"`
	Emoji    string `json:"emoji"`
	Reaction string `json:"reaction"`
}
