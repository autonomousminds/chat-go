package instagram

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
	"github.com/autonomousminds/chat-go/internal/httpbody"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/markdown"
)

// maxRequestSize caps the size of a webhook body.
const maxRequestSize = 4 << 20

// ServeHTTP receives the account's webhooks. It answers the GET Meta sends
// to subscribe the webhook, checks the signature of every POST, and hands
// messages, deletions, button presses and reactions to the Chat. Echoes of the
// account's own messages, deliveries and reads are acknowledged and
// dropped.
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
			host.Logger().WarnContext(ctx, "instagram: webhook verification failed", "mode", r.URL.Query().Get("hub.mode"))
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

	body, ok := httpbody.Read(w, r, maxRequestSize)
	if !ok {
		return
	}
	if !meta.VerifySignature(body, r.Header.Get("X-Hub-Signature-256"), a.cfg.AppSecret) {
		host.Logger().WarnContext(ctx, "instagram: rejected webhook", "error", chat.ErrUnauthorized)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var payload Webhook
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if payload.Object != "instagram" {
		http.Error(w, "not an Instagram subscription", http.StatusNotFound)
		return
	}
	var failed error
	var deletions []chat.MessageDeletedEvent
	for _, entry := range payload.Entry {
		for i := range entry.Messaging {
			deletion, err := a.dispatch(ctx, host, entry.ID, &entry.Messaging[i])
			failed = errors.Join(failed, err)
			if deletion != nil {
				deletions = append(deletions, *deletion)
			}
		}
	}
	if failed != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	// Only now: the Chat drops the other events when the webhook comes again,
	// but not these.
	for _, e := range deletions {
		host.ProcessMessageDeleted(ctx, e)
	}
	_, _ = io.WriteString(w, "EVENT_RECEIVED") // the status is sent; a failed write has no one to tell
}

// dispatch hands one messaging event of the account accountID to the Chat.
// A quick reply is a button press, not a message. A deletion is returned
// instead, for the caller to deliver.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, accountID string, e *Event) (*chat.MessageDeletedEvent, error) {
	if e.Message != nil && e.Message.IsEcho {
		return nil, nil
	}
	t := ThreadID{AccountID: accountID, UserID: e.Sender.ID}
	if t.validate() != nil {
		host.Logger().WarnContext(ctx, "instagram: event without a valid account or sender", "account", accountID, "sender", e.Sender.ID)
		return nil, nil //nolint:nilerr // sent again, it would be the same
	}
	threadID := t.String()
	var deletion *chat.MessageDeletedEvent
	var failed error
	switch {
	case e.Message != nil && e.Message.IsDeleted:
		deletion = &chat.MessageDeletedEvent{
			Adapter: a, ThreadID: threadID, ChannelID: threadID, MessageID: e.Message.MID,
			DeletedAt: time.UnixMilli(e.Timestamp).UTC(), Raw: e,
		}
	case e.Message != nil && e.Message.QuickReply != nil:
		if e.Message.QuickReply.Payload != "" {
			failed = host.ProcessAction(ctx, a.action(e, threadID, e.Message.QuickReply.Payload, e.Message.MID))
		}
	case e.Message != nil:
		failed = host.ProcessMessage(ctx, a, threadID, a.parseMessage(e, threadID))
	}
	if e.Postback != nil {
		failed = errors.Join(failed, host.ProcessAction(ctx, a.action(e, threadID, e.Postback.Payload, e.Postback.MID)))
	}
	if e.Reaction != nil {
		raw := e.Reaction.Emoji
		if raw == "" {
			raw = e.Reaction.Reaction
		}
		failed = errors.Join(failed, host.ProcessReaction(ctx, chat.ReactionEvent{
			Adapter:    a,
			ThreadID:   threadID,
			MessageID:  e.Reaction.MID,
			Emoji:      a.emoji.FromUnicode(raw),
			RawEmoji:   raw,
			Added:      e.Reaction.Action == "react",
			User:       author(e.Sender.ID),
			Raw:        e,
			DeliveryID: deliveryID(e, e.Reaction.MID, e.Reaction.Action, raw),
		}))
	}
	return deletion, failed
}

// action converts a quick reply or postback to a button press. Payloads the
// SDK did not write keep their whole text as the action ID.
func (a *Adapter) action(e *Event, threadID, payload, messageID string) chat.ActionEvent {
	actionID, value, _ := callback.Decode(payload, "instagram_callback")
	if messageID == "" {
		messageID = "action:" + strconv.FormatInt(e.Timestamp, 10)
	}
	return chat.ActionEvent{
		Adapter: a, ThreadID: threadID, MessageID: messageID,
		ActionID: actionID, Value: value, User: author(e.Sender.ID), Raw: e, DeliveryID: deliveryID(e, messageID, actionID, value),
	}
}

// deliveryID identifies an event in Meta's redeliveries of it. Events have no
// ID of their own, but keep their time and content.
func deliveryID(e *Event, parts ...string) string {
	return strings.Join(append(parts, e.Sender.ID, strconv.FormatInt(e.Timestamp, 10)), ":")
}

// parseMessage converts a message from a person to a chat.Message. Every
// message to the account is addressed to the bot, so it is a mention.
func (a *Adapter) parseMessage(e *Event, threadID string) *chat.Message {
	text := e.Message.Text
	return &chat.Message{
		ID:             e.Message.MID,
		ThreadID:       threadID,
		Text:           text,
		Formatted:      markdown.Parse(text),
		Raw:            e,
		Author:         author(e.Sender.ID),
		Attachments:    a.attachments(e.Message),
		IsMention:      true,
		MentionChecked: true,
		Metadata:       chat.MessageMetadata{DateSent: time.UnixMilli(e.Timestamp).UTC()},
	}
}

// attachments converts the attachments that have a URL, and the story a
// message replies to. Their files are on Meta's CDN, at URLs that need no
// token.
func (a *Adapter) attachments(m *Message) []chat.Attachment {
	in := m.Attachments
	if m.ReplyTo != nil && m.ReplyTo.Story != nil && m.ReplyTo.Story.URL != "" {
		story := Attachment{Type: "story_mention"}
		story.Payload.ID, story.Payload.URL = m.ReplyTo.Story.ID, m.ReplyTo.Story.URL
		in = append(in[:len(in):len(in)], story)
	}
	var out []chat.Attachment
	for _, att := range in {
		if att.Payload.URL == "" {
			continue
		}
		meta := map[string]string{"instagramType": att.Type}
		if att.Payload.ID != "" {
			meta["instagramMediaId"] = att.Payload.ID
		}
		out = append(out, a.RehydrateAttachment(chat.Attachment{
			Type:          attachmentType(att.Type),
			URL:           att.Payload.URL,
			FetchMetadata: meta,
		}))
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
		return a.graph.Download(ctx, "download attachment", u, false, maxOtherSize)
	}
	return att
}

func attachmentType(t string) chat.AttachmentType {
	switch t {
	case "image", "story_mention":
		return chat.AttachmentImage
	case "video", "ig_reel", "reel":
		return chat.AttachmentVideo
	case "audio":
		return chat.AttachmentAudio
	}
	return chat.AttachmentFile
}

// author is the person with the Instagram-scoped ID id. Webhooks carry no
// name; Profile looks one up.
func author(id string) chat.Author {
	return chat.Author{UserID: id, UserName: id, FullName: id}
}

// Webhook is the body of an Instagram messaging webhook.
//
// See https://developers.facebook.com/docs/instagram-platform/webhooks
type Webhook struct {
	Object string  `json:"object"`
	Entry  []Entry `json:"entry"`
}

// Entry is the events of one account in a webhook.
type Entry struct {
	// ID is the professional account's ID.
	ID        string  `json:"id"`
	Time      int64   `json:"time"`
	Messaging []Event `json:"messaging"`
}

// Event is one messaging event: a message, an echo of the account's own
// message, a quick reply, a postback, a reaction, a delivery or a read.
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
	MID           string       `json:"mid"`
	Text          string       `json:"text,omitempty"`
	IsEcho        bool         `json:"is_echo,omitempty"`
	IsDeleted     bool         `json:"is_deleted,omitempty"`
	IsUnsupported bool         `json:"is_unsupported,omitempty"`
	Attachments   []Attachment `json:"attachments,omitempty"`
	QuickReply    *struct {
		Payload string `json:"payload"`
	} `json:"quick_reply,omitempty"`
	ReplyTo *struct {
		MID   string `json:"mid,omitempty"`
		Story *struct {
			ID  string `json:"id,omitempty"`
			URL string `json:"url,omitempty"`
		} `json:"story,omitempty"`
	} `json:"reply_to,omitempty"`
}

// Attachment is a file, shared post or story mention in a message.
type Attachment struct {
	// Type is "image", "video", "audio", "file", "share", "story_mention",
	// "ig_post", "ig_reel" or "reel".
	Type    string `json:"type"`
	Payload struct {
		ID           string `json:"id,omitempty"`
		AttachmentID string `json:"attachment_id,omitempty"`
		URL          string `json:"url,omitempty"`
	} `json:"payload"`
}

// UnmarshalJSON decodes an attachment, whose payload.id Meta sends as a
// string or, for shared posts, a number.
func (a *Attachment) UnmarshalJSON(data []byte) error {
	type plain Attachment
	raw := struct {
		*plain
		Payload struct {
			ID           json.RawMessage `json:"id"`
			AttachmentID string          `json:"attachment_id"`
			URL          string          `json:"url"`
		} `json:"payload"`
	}{plain: (*plain)(a)}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	a.Payload.AttachmentID, a.Payload.URL = raw.Payload.AttachmentID, raw.Payload.URL
	a.Payload.ID = ""
	if id := string(raw.Payload.ID); id != "null" {
		a.Payload.ID = strings.Trim(id, `"`)
	}
	return nil
}

// Postback is the press of a template's postback button.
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
	Emoji    string `json:"emoji,omitempty"`
	Reaction string `json:"reaction,omitempty"`
}
