package x

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// maxRequestSize bounds a webhook body.
const maxRequestSize = 4 << 20

// ServeHTTP receives the X Activity API's webhooks. A GET is X's
// challenge-response check, answered with the HMAC of its crc_token. A POST
// must be signed with the consumer secret; its mentions of the bot and its
// DMs go to the Chat, and other events are acknowledged and dropped.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.answerCRC(w, r)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestSize))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !a.validSignature(body, r.Header.Get(signatureHeader)) {
		host.Logger().WarnContext(ctx, "x: rejected webhook", "error", chat.ErrUnauthorized)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	events, err := parseEnvelope(body)
	if err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	var failed error
	for _, raw := range events {
		var e Event
		if err := json.Unmarshal(raw, &e); err != nil {
			// X would send an unreadable event again for nothing, and the
			// others of the delivery with it.
			host.Logger().WarnContext(ctx, "x: skipping an unreadable event", "error", err)
			continue
		}
		failed = errors.Join(failed, a.dispatch(ctx, host, &e))
	}
	if failed != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "OK") // the status is sent; a failed write has no one to tell
}

// Event is one X Activity API event.
type Event struct {
	EventType string          `json:"event_type"`
	EventUUID string          `json:"event_uuid,omitempty"`
	Filter    *EventFilter    `json:"filter,omitempty"`
	Tag       string          `json:"tag,omitempty"`
	Payload   json.RawMessage `json:"payload"`
	Includes  *Includes       `json:"includes,omitempty"`
}

// EventFilter is the subscription filter an event matched.
type EventFilter struct {
	UserID string `json:"user_id,omitempty"`
}

// Includes holds the objects an event's payload refers to by ID.
type Includes struct {
	Users []User `json:"users,omitempty"`
	Posts []Post `json:"tweets,omitempty"`
}

// ExtractPost returns the post of a post.mention.create payload, and its
// author from users or from the payload itself. The Activity API sends the
// post as the payload; a post nested under "post", "tweet" or "data" is
// accepted too. It returns nil when the payload holds no post.
func ExtractPost(payload json.RawMessage, users []User) (*Post, *User) {
	post := asPost(payload)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(payload, &fields) // a payload that is no object has no nested post
	for _, key := range []string{"post", "tweet", "data"} {
		if post != nil {
			break
		}
		post = asPost(fields[key])
	}
	if post == nil {
		return nil, nil
	}
	if u := findUser(users, post.AuthorID); u != nil {
		return post, u
	}
	for _, key := range []string{"author", "user"} {
		var u User
		if json.Unmarshal(fields[key], &u) == nil && u.ID != "" {
			return post, &u
		}
	}
	return post, nil
}

// A DM is one direct message of a DM event, with its sender when X
// included them.
type DM struct {
	Event  DMEvent
	Sender *User
}

// ExtractDMs returns the messages of a dm.received or dm.sent payload, in
// order. DM payloads use the Account Activity shape: direct_message_events
// of message_create items, and the users they name in a map by ID; users is
// consulted for senders the map lacks. A delivery can carry several
// messages.
func ExtractDMs(payload json.RawMessage, users []User) []DM {
	var p struct {
		Events []struct {
			ID               string `json:"id"`
			CreatedTimestamp string `json:"created_timestamp"`
			MessageCreate    *struct {
				SenderID string `json:"sender_id"`
				Target   struct {
					RecipientID string `json:"recipient_id"`
				} `json:"target"`
				MessageData struct {
					Text string `json:"text"`
				} `json:"message_data"`
			} `json:"message_create"`
		} `json:"direct_message_events"`
		Users map[string]struct {
			Data *User `json:"data"`
		} `json:"users"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return nil
	}
	var dms []DM
	for _, e := range p.Events {
		mc := e.MessageCreate
		if mc == nil || e.ID == "" {
			continue
		}
		dm := DM{Event: DMEvent{
			ID:               e.ID,
			Text:             mc.MessageData.Text,
			SenderID:         mc.SenderID,
			RecipientID:      mc.Target.RecipientID,
			CreatedTimestamp: e.CreatedTimestamp,
		}}
		if u := p.Users[mc.SenderID].Data; u != nil {
			dm.Sender = u
		} else {
			dm.Sender = findUser(users, mc.SenderID)
		}
		dms = append(dms, dm)
	}
	return dms
}

// ParseMessage rebuilds the message of a RawMessage, such as one saved
// earlier, and keeps it for FetchMessages.
func (a *Adapter) ParseMessage(raw *RawMessage) (*chat.Message, error) {
	var m *chat.Message
	switch {
	case raw.Kind == KindPost && raw.Post != nil:
		m = a.postMessage(raw, postThread(raw.Post), false, false)
	case raw.Kind == KindDM && raw.DMEvent != nil:
		participant := cmp.Or(a.otherParticipant(raw.DMEvent), raw.DMEvent.ID)
		m = a.dmMessage(raw, ThreadID{Kind: KindDM, ConversationID: participant}.String())
	default:
		return nil, ErrInvalidRaw
	}
	a.cache.put(m)
	return m, nil
}

// dispatch hands one event to the Chat.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, e *Event) error {
	var users []User
	if e.Includes != nil {
		users = e.Includes.Users
	}
	switch e.EventType {
	case "post.mention.create":
		post, author := ExtractPost(e.Payload, users)
		if post == nil {
			host.Logger().WarnContext(ctx, "x: mention without a post", "event", e.EventUUID)
			return nil
		}
		if isRepost(post, e.Includes) {
			host.Logger().DebugContext(ctx, "x: ignoring a repost of a mention", "id", post.ID)
			return nil
		}
		threadID := postThread(post)
		a.replyTo.set(threadID, post.ID)
		m := a.postMessage(&RawMessage{Kind: KindPost, Post: post, Author: author}, threadID, false, true)
		a.cache.put(m)
		return host.ProcessMessage(ctx, a, threadID, m)
	case "dm.received", "dm.sent":
		dms := ExtractDMs(e.Payload, users)
		if len(dms) == 0 {
			host.Logger().WarnContext(ctx, "x: DM event without messages", "event", e.EventUUID)
			return nil
		}
		var failed error
		for _, dm := range dms {
			participant := a.otherParticipant(&dm.Event)
			if participant == "" {
				host.Logger().WarnContext(ctx, "x: DM without participants", "id", dm.Event.ID)
				continue
			}
			threadID := ThreadID{Kind: KindDM, ConversationID: participant}.String()
			m := a.dmMessage(&RawMessage{Kind: KindDM, DMEvent: &dm.Event, Sender: dm.Sender}, threadID)
			a.cache.put(m)
			failed = errors.Join(failed, host.ProcessMessage(ctx, a, threadID, m))
		}
		return failed
	default:
		host.Logger().DebugContext(ctx, "x: ignoring event", "type", e.EventType)
	}
	return nil
}

// postMessage converts a post. Only a mention event decides IsMention; a
// post rebuilt or fetched leaves it to the Chat, which looks for the
// handle in the text.
func (a *Adapter) postMessage(raw *RawMessage, threadID string, isMe, mention bool) *chat.Message {
	p := raw.Post
	sent, err := time.Parse(time.RFC3339, p.CreatedAt)
	if err != nil {
		sent = time.Now()
	}
	isMe = isMe || a.sentByAdapter(p.ID)
	text := p.fullText()
	return &chat.Message{
		ID:             p.ID,
		ThreadID:       threadID,
		Text:           text,
		Formatted:      ParseText(text),
		Raw:            raw,
		Author:         a.author(p.AuthorID, raw.Author, isMe),
		IsMention:      mention,
		MentionChecked: mention,
		Metadata:       chat.MessageMetadata{DateSent: sent},
	}
}

// dmMessage converts a DM. A DM is the bot's own when the adapter sent it
// or the bot account did: the second needs no memory, so the echo of a DM
// sent by another instance, or before a restart, is never answered.
func (a *Adapter) dmMessage(raw *RawMessage, threadID string) *chat.Message {
	e := raw.DMEvent
	botID, _ := a.identity()
	isMe := a.sentByAdapter(e.ID) || botID != "" && e.SenderID == botID
	sent := e.sentAt()
	if sent.IsZero() {
		sent = time.Now()
	}
	return &chat.Message{
		ID:        e.ID,
		ThreadID:  threadID,
		Text:      e.Text,
		Formatted: ParseText(e.Text),
		Raw:       raw,
		Author:    a.author(e.SenderID, raw.Sender, isMe),
		Metadata:  chat.MessageMetadata{DateSent: sent},
	}
}

// otherParticipant returns the user ID of the person the bot talks to in
// a DM: the sender of a DM to the bot, the recipient of the bot's own.
func (a *Adapter) otherParticipant(e *DMEvent) string {
	if botID, _ := a.identity(); botID != "" && e.SenderID == botID {
		return e.RecipientID
	}
	return cmp.Or(e.SenderID, e.RecipientID)
}

func (a *Adapter) author(userID string, u *User, isMe bool) chat.Author {
	if userID == "" && u != nil {
		userID = u.ID
	}
	if userID == "" {
		userID = "unknown"
	}
	var name, handle string
	if u != nil {
		name, handle = u.Name, u.Username
	}
	userName := cmp.Or(handle, name, userID)
	bot := chat.BotUnknown
	if isMe {
		_, userName = a.identity()
		bot = chat.Bot
	}
	return chat.Author{
		UserID:   userID,
		UserName: userName,
		FullName: cmp.Or(name, userName),
		IsBot:    bot,
		IsMe:     isMe,
	}
}

// sentByAdapter reports whether the adapter created the post or DM. Other
// activity of the bot's account, such as posts its owner writes by hand,
// reaches the handlers.
func (a *Adapter) sentByAdapter(id string) bool {
	_, ok := a.sent.get(id)
	return ok
}

// isRepost reports whether a post only reposts another: X sends a mention
// event for every repost of a post that mentions the bot, which asks the bot
// nothing. An event may name the original in its includes alone.
func isRepost(p *Post, includes *Includes) bool {
	for _, r := range p.ReferencedPosts {
		if r.Type == "retweeted" {
			return true
		}
	}
	return strings.HasPrefix(p.Text, "RT @") && includes != nil &&
		slices.ContainsFunc(includes.Posts, func(o Post) bool { return o.ID != p.ID })
}

// postThread returns the thread of a post: its conversation, which a post
// that starts one lacks.
func postThread(p *Post) string {
	return ThreadID{Kind: KindPost, ConversationID: cmp.Or(p.ConversationID, p.ID)}.String()
}

// Webhook signatures and CRC responses are "sha256=" and the base64
// HMAC-SHA256 of the body or token, keyed by the consumer secret.
const (
	signatureHeader = "X-Twitter-Webhooks-Signature"
	signaturePrefix = "sha256="
)

// crcToken is the form of X's CRC tokens. Answering only these keeps the
// check from signing a forged webhook body.
var crcToken = regexp.MustCompile(`^[A-Za-z0-9+/=_-]{16,128}$`)

// answerCRC answers X's challenge-response check.
func (a *Adapter) answerCRC(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("crc_token")
	if !crcToken.MatchString(token) {
		http.Error(w, "invalid crc_token", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// The status is sent; a failed write has no one to tell.
	_ = json.NewEncoder(w).Encode(map[string]string{"response_token": a.sign([]byte(token))})
}

func (a *Adapter) validSignature(body []byte, header string) bool {
	given, ok := strings.CutPrefix(header, signaturePrefix)
	if !ok {
		return false
	}
	got, err := base64.StdEncoding.DecodeString(given)
	if err != nil {
		return false
	}
	return hmac.Equal(got, a.mac(body))
}

func (a *Adapter) sign(data []byte) string {
	return signaturePrefix + base64.StdEncoding.EncodeToString(a.mac(data))
}

func (a *Adapter) mac(data []byte) []byte {
	h := hmac.New(sha256.New, []byte(a.cfg.ConsumerSecret))
	h.Write(data)
	return h.Sum(nil)
}

// parseEnvelope splits a delivery, {"data": event} or {"data": [events]},
// into its events.
func parseEnvelope(body []byte) ([]json.RawMessage, error) {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	data := bytes.TrimSpace(envelope.Data)
	switch {
	case len(data) == 0 || string(data) == "null":
		return nil, nil
	case data[0] == '[':
		var events []json.RawMessage
		err := json.Unmarshal(data, &events)
		return events, err
	}
	return []json.RawMessage{data}, nil
}

// asPost decodes raw as a post when it is an object with a string id and
// text.
func asPost(raw json.RawMessage) *Post {
	var probe struct {
		ID   *string `json:"id"`
		Text *string `json:"text"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &probe) != nil || probe.ID == nil || probe.Text == nil || *probe.ID == "" {
		return nil
	}
	var p Post
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return &p
}

func findUser(users []User, id string) *User {
	if id == "" {
		return nil
	}
	for i := range users {
		if users[i].ID == id {
			return &users[i]
		}
	}
	return nil
}
