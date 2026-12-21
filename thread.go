package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sync"
	"sync/atomic"
	"time"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// A Thread is a conversation the bot can post in: a Slack thread, a Teams
// reply chain, a WhatsApp chat. Handlers receive one for the message they
// handle; Chat.Thread returns one for any thread ID.
//
// A Thread is safe for concurrent use.
type Thread struct {
	chat       *Chat
	adapter    Adapter
	id         string
	channelID  string
	isDM       bool
	visibility ChannelVisibility

	current           *Message   // the message being handled, if any
	skipped           []*Message // queued messages folded into this turn
	subscribedContext bool
	typing            atomic.Bool

	mu     sync.Mutex
	recent []*Message
}

func (c *Chat) newThread(_ context.Context, a Adapter, threadID string, current *Message) *Thread {
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		channelID = threadID
	}
	return &Thread{
		chat:       c,
		adapter:    a,
		id:         threadID,
		channelID:  channelID,
		isDM:       c.isDM(a, threadID),
		visibility: VisibilityUnknown,
		current:    current,
	}
}

// ID returns the thread's ID.
func (t *Thread) ID() string { return t.id }

// ChannelID returns the ID of the channel holding the thread.
func (t *Thread) ChannelID() string { return t.channelID }

// Adapter returns the thread's adapter.
func (t *Thread) Adapter() Adapter { return t.adapter }

// IsDM reports whether the thread is a direct conversation.
func (t *Thread) IsDM() bool { return t.isDM }

// Channel returns the channel holding the thread.
func (t *Thread) Channel() *Channel { return t.chat.newChannel(t.adapter, t.channelID) }

// Skipped returns the messages that arrived while the previous handler ran
// and were folded into this turn by the Queue, Debounce or Burst strategy,
// oldest first. The message being handled is not among them.
func (t *Thread) Skipped() []*Message { return t.skipped }

// Post posts m in the thread.
func (t *Thread) Post(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	return traced(ctx, t.chat, "chat.thread.post", t.adapter, func(ctx context.Context) (*PostedMessage, error) {
		return t.post(ctx, m)
	})
}

func (t *Thread) post(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	sent, err := t.adapter.PostMessage(ctx, t.id, m)
	if terr := t.finishTyping(ctx, SessionActive); err == nil {
		err = terr
	}
	if err != nil {
		return nil, err
	}
	return t.posted(ctx, sent, m, nil)
}

// Stream posts a reply whose text arrives in chunks, such as tokens from a
// language model. Adapters with native streaming (Slack) stream it; others
// post a placeholder and edit it as text arrives. The stream ends when
// chunks ends, yields an error, or ctx is cancelled.
func (t *Thread) Stream(ctx context.Context, chunks iter.Seq2[StreamChunk, error], opts StreamOptions) (*PostedMessage, error) {
	return traced(ctx, t.chat, "chat.thread.post", t.adapter, func(ctx context.Context) (*PostedMessage, error) {
		return t.stream(ctx, chunks, opts)
	})
}

func (t *Thread) stream(ctx context.Context, chunks iter.Seq2[StreamChunk, error], opts StreamOptions) (*PostedMessage, error) {
	if opts.UpdateInterval == 0 {
		opts.UpdateInterval = t.chat.cfg.StreamingUpdateInterval
	}
	if opts.Placeholder == nil {
		opts.Placeholder = t.chat.cfg.StreamingPlaceholder
	}
	if t.current != nil && opts.RecipientUserID == "" {
		opts.RecipientUserID = t.current.Author.UserID
	}
	if !t.chat.traits(t.adapter).ReasoningChunks {
		chunks = withoutReasoning(chunks)
	}
	var text string
	tapped := func(yield func(StreamChunk, error) bool) {
		for c, err := range chunks {
			text += c.Markdown
			if !yield(c, err) {
				return
			}
		}
	}
	if s, ok := t.adapter.(Streamer); ok {
		sent, err := s.Stream(ctx, t.id, untilDone(ctx, tapped), opts)
		if terr := t.finishTyping(ctx, opts.SessionStatus); err == nil {
			err = terr
		}
		if err != nil {
			return nil, err
		}
		if sent != nil {
			return t.posted(ctx, sent, PostableMessage{Markdown: text, AIGenerated: opts.AIGenerated, FeedbackButtons: opts.FeedbackButtons}, nil)
		}
	}
	sent, m, err := t.fallbackStream(ctx, untilDone(ctx, tapped), opts)
	if terr := t.finishTyping(context.WithoutCancel(ctx), opts.SessionStatus); err == nil {
		err = terr
	}
	if err != nil {
		return nil, err
	}
	return t.posted(ctx, sent, m, nil)
}

// Reply posts m as a native reply to target, such as a quote reply. It
// returns an error wrapping ErrNotSupported on platforms without replies.
func (t *Thread) Reply(ctx context.Context, target *Message, m PostableMessage) (*PostedMessage, error) {
	r, ok := t.adapter.(Replier)
	if !ok {
		return nil, NotSupported(t.adapter.Name(), "replies")
	}
	if target.ThreadID != "" && target.ThreadID != t.id {
		return nil, fmt.Errorf("chat: cannot reply in %s to a message from %s", t.id, target.ThreadID)
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	sent, err := r.Reply(ctx, t.id, target.ID, m)
	if err != nil {
		return nil, err
	}
	return t.posted(ctx, sent, m, target)
}

// PostEphemeral posts m so that only the user sees it. Where the platform
// has no such messages and fallbackToDM is true, it sends m as a direct
// message instead and reports usedDM. Otherwise it returns an error wrapping
// ErrNotSupported.
func (t *Thread) PostEphemeral(ctx context.Context, userID string, m PostableMessage, fallbackToDM bool) (sent *SentMessage, usedDM bool, err error) {
	if err := m.validate(); err != nil {
		return nil, false, err
	}
	if p, ok := t.adapter.(EphemeralPoster); ok {
		sent, err := p.PostEphemeral(ctx, t.id, userID, m)
		return sent, false, err
	}
	opener, ok := t.adapter.(DMOpener)
	if !fallbackToDM || !ok {
		return nil, false, NotSupported(t.adapter.Name(), "ephemeral messages")
	}
	dm, err := opener.OpenDM(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	sent, err = t.adapter.PostMessage(ctx, dm, m)
	return sent, true, err
}

// Schedule delivers m at the given time. It returns an error wrapping
// ErrNotSupported on platforms without scheduled messages.
func (t *Thread) Schedule(ctx context.Context, m PostableMessage, at time.Time) (*ScheduledMessage, error) {
	s, ok := t.adapter.(Scheduler)
	if !ok {
		return nil, NotSupported(t.adapter.Name(), "scheduled messages")
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	return s.ScheduleMessage(ctx, t.id, m, at)
}

// Subscribe makes every later message in the thread go to the
// OnSubscribedMessage handlers. The message being handled does not.
func (t *Thread) Subscribe(ctx context.Context) error {
	if err := t.chat.state.Subscribe(ctx, t.id); err != nil {
		return err
	}
	if o, ok := t.adapter.(SubscriptionObserver); ok {
		return o.OnThreadSubscribe(ctx, t.id)
	}
	return nil
}

// Unsubscribe ends the thread's subscription.
func (t *Thread) Unsubscribe(ctx context.Context) error {
	return t.chat.state.Unsubscribe(ctx, t.id)
}

// IsSubscribed reports whether the thread is subscribed.
func (t *Thread) IsSubscribed(ctx context.Context) (bool, error) {
	if t.subscribedContext {
		return true, nil
	}
	return t.chat.state.IsSubscribed(ctx, t.id)
}

// State decodes the thread's state into dst and reports whether there was
// any. State is a JSON object kept for 30 days after its last change.
func (t *Thread) State(ctx context.Context, dst any) (bool, error) {
	return getState(ctx, t.chat.state, threadStateKey(t.id), dst)
}

// SetState replaces the thread's state with v, which must encode to a JSON
// object.
func (t *Thread) SetState(ctx context.Context, v any) error {
	return setState(ctx, t.chat.state, threadStateKey(t.id), v)
}

// MergeState sets the given top-level fields of the thread's state and
// keeps the others.
func (t *Thread) MergeState(ctx context.Context, fields map[string]any) error {
	return mergeState(ctx, t.chat.state, threadStateKey(t.id), fields)
}

// StartTyping shows a typing indicator, with a status such as "Searching…"
// where the platform shows one. The next post clears it.
func (t *Thread) StartTyping(ctx context.Context, status string) error {
	opts := TypingOptions{Status: status}
	if t.current != nil {
		opts.MessageID, opts.InitiatorUserID = t.current.ID, t.current.Author.UserID
	}
	if err := t.adapter.StartTyping(ctx, t.id, opts); err != nil {
		return err
	}
	t.typing.Store(true)
	return nil
}

// MarkAsRead sends a read receipt for the message with the given ID, or for
// the message being handled when messageID is "".
func (t *Thread) MarkAsRead(ctx context.Context, messageID string) error {
	r, ok := t.adapter.(ReadMarker)
	if !ok {
		return NotSupported(t.adapter.Name(), "read receipts")
	}
	if messageID == "" {
		if t.current == nil {
			return errors.New("chat: MarkAsRead needs a message ID outside a message handler")
		}
		messageID = t.current.ID
	}
	return r.MarkAsRead(ctx, t.id, messageID)
}

// MentionUser returns the markup that @-mentions a user on the thread's
// platform.
func (t *Thread) MentionUser(userID string) string {
	if m, ok := t.adapter.(Mentioner); ok {
		return m.MentionUser(userID)
	}
	return "<@" + userID + ">"
}

// Messages iterates over the thread's messages, newest first, fetching pages
// as the loop goes.
func (t *Thread) Messages(ctx context.Context) iter.Seq2[*Message, error] {
	return t.iterate(ctx, Backward, 0)
}

// AllMessages iterates over the thread's messages, oldest first.
func (t *Thread) AllMessages(ctx context.Context) iter.Seq2[*Message, error] {
	return t.iterate(ctx, Forward, 100)
}

// FetchMessages returns one page of the thread's messages, oldest first
// within the page. For adapters that keep history in the state store
// (Traits.PersistThreadHistory), a platform page with no messages is served
// from that history instead.
func (t *Thread) FetchMessages(ctx context.Context, opts FetchOptions) (*MessagePage, error) {
	page, err := t.adapter.FetchMessages(ctx, t.id, opts)
	if err != nil {
		return nil, err
	}
	return t.chat.historyPage(ctx, t.adapter, t.id, page, opts)
}

// Participants returns the people, not bots, who wrote in the thread.
func (t *Thread) Participants(ctx context.Context) ([]Author, error) {
	seen := map[string]bool{}
	var out []Author
	add := func(a Author) {
		if a.IsMe || a.IsBot == Bot || seen[a.UserID] {
			return
		}
		seen[a.UserID] = true
		out = append(out, a)
	}
	if t.current != nil {
		add(t.current.Author)
	}
	for m, err := range t.AllMessages(ctx) {
		if err != nil {
			return nil, err
		}
		add(m.Author)
	}
	return out, nil
}

// RecentMessages returns the messages loaded by the last Refresh.
func (t *Thread) RecentMessages() []*Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.recent
}

// Refresh loads the thread's latest 50 messages into RecentMessages.
func (t *Thread) Refresh(ctx context.Context) error {
	page, err := t.adapter.FetchMessages(ctx, t.id, FetchOptions{Limit: 50})
	if err != nil {
		return err
	}
	msgs := page.Messages
	if len(msgs) == 0 && t.chat.traits(t.adapter).PersistThreadHistory {
		if msgs, err = t.chat.storedHistory(ctx, t.adapter, t.id, 50); err != nil {
			return err
		}
	}
	t.mu.Lock()
	t.recent = msgs
	t.mu.Unlock()
	return nil
}

// MarshalJSON encodes the thread in the TypeScript SDK's SerializedThread
// format. Chat.ThreadFromJSON restores it.
func (t *Thread) MarshalJSON() ([]byte, error) {
	return json.Marshal(serializedThread{
		Type: "chat:Thread", ID: t.id, ChannelID: t.channelID, Visibility: t.visibility,
		Current: t.current, IsDM: t.isDM, Adapter: t.adapter.Name(),
	})
}

// ThreadFromJSON restores a thread encoded by Thread.MarshalJSON, by this
// SDK or the TypeScript one.
func (c *Chat) ThreadFromJSON(data []byte) (*Thread, error) {
	var s serializedThread
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	a, ok := c.adapters[s.Adapter]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAdapter, s.Adapter)
	}
	t := c.newThread(c.ctx, a, s.ID, s.Current)
	t.isDM, t.visibility = s.IsDM, s.Visibility
	if s.ChannelID != "" {
		t.channelID = s.ChannelID
	}
	if t.current != nil {
		t.current = c.rehydrate(a, t.current)
	}
	return t, nil
}

type serializedThread struct {
	Type       string            `json:"_type"`
	Adapter    string            `json:"adapterName"`
	ID         string            `json:"id"`
	ChannelID  string            `json:"channelId"`
	Visibility ChannelVisibility `json:"channelVisibility,omitempty"`
	Current    *Message          `json:"currentMessage,omitempty"`
	IsDM       bool              `json:"isDM"`
}

// PostedMessage is a message the bot posted. Its methods change it on the
// platform.
type PostedMessage struct {
	Message
	thread *Thread
}

// Edit replaces the message's content.
func (p *PostedMessage) Edit(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	if _, err := p.thread.adapter.EditMessage(ctx, p.ThreadID, p.ID, m); err != nil {
		return nil, err
	}
	edited := p.thread.sentMessage(&SentMessage{ID: p.ID, ThreadID: p.ThreadID}, m, p.ReplyTo)
	edited.Metadata = MessageMetadata{DateSent: p.Metadata.DateSent, Edited: true, EditedAt: time.Now()}
	return &PostedMessage{Message: *edited, thread: p.thread}, nil
}

// Delete deletes the message.
func (p *PostedMessage) Delete(ctx context.Context) error {
	return p.thread.adapter.DeleteMessage(ctx, p.ThreadID, p.ID)
}

// AddReaction adds the bot's reaction.
func (p *PostedMessage) AddReaction(ctx context.Context, e Emoji) error {
	return p.thread.adapter.AddReaction(ctx, p.ThreadID, p.ID, e)
}

// RemoveReaction removes the bot's reaction.
func (p *PostedMessage) RemoveReaction(ctx context.Context, e Emoji) error {
	return p.thread.adapter.RemoveReaction(ctx, p.ThreadID, p.ID, e)
}

// Posted wraps a message from the thread so the bot can edit or delete it,
// such as one restored from JSON.
func (t *Thread) Posted(m *Message) *PostedMessage { return &PostedMessage{Message: *m, thread: t} }

// posted builds the PostedMessage for a sent message and records it in the
// thread's history when the Chat keeps one.
func (t *Thread) posted(ctx context.Context, sent *SentMessage, m PostableMessage, replyTo *Message) (*PostedMessage, error) {
	msg := t.sentMessage(sent, m, replyTo)
	if t.chat.traits(t.adapter).PersistThreadHistory {
		if err := appendHistory(ctx, t.chat.state, t.id, msg); err != nil {
			return nil, err
		}
	}
	return &PostedMessage{Message: *msg, thread: t}, nil
}

func (t *Thread) sentMessage(sent *SentMessage, m PostableMessage, replyTo *Message) *Message {
	threadID := sent.ThreadID
	if threadID == "" {
		threadID = t.id
	}
	text, formatted := m.content()
	name := t.adapter.UserName()
	return &Message{
		ID:          sent.ID,
		ThreadID:    threadID,
		Text:        text,
		Formatted:   formatted,
		Raw:         sent.Raw,
		Author:      Author{UserID: "self", UserName: name, FullName: name, IsBot: Bot, IsMe: true},
		Metadata:    MessageMetadata{DateSent: time.Now()},
		Attachments: m.Attachments,
		ReplyTo:     replyTo,
	}
}

func (t *Thread) finishTyping(ctx context.Context, status SessionStatus) error {
	if !t.typing.Swap(false) {
		return nil
	}
	if s, ok := t.adapter.(TypingStopper); ok {
		if status == "" {
			status = SessionActive
		}
		return s.StopTyping(ctx, t.id, status)
	}
	return nil
}

func (t *Thread) iterate(ctx context.Context, dir FetchDirection, limit int) iter.Seq2[*Message, error] {
	return func(yield func(*Message, error) bool) {
		cursor := ""
		any := false
		for {
			page, err := t.adapter.FetchMessages(ctx, t.id, FetchOptions{Cursor: cursor, Limit: limit, Direction: dir})
			if err != nil {
				yield(nil, err)
				return
			}
			msgs := page.Messages
			for i := range msgs {
				m := msgs[i]
				if dir == Backward {
					// Pages are oldest first; walk each from its end.
					m = msgs[len(msgs)-1-i]
				}
				any = true
				if !yield(m, nil) {
					return
				}
			}
			if len(msgs) == 0 || page.NextCursor == "" || page.NextCursor == cursor {
				break
			}
			cursor = page.NextCursor
		}
		if any || !t.chat.traits(t.adapter).PersistThreadHistory {
			return
		}
		cached, err := t.chat.storedHistory(ctx, t.adapter, t.id, 0)
		if err != nil {
			yield(nil, err)
			return
		}
		for i := range cached {
			m := cached[i]
			if dir == Backward {
				m = cached[len(cached)-1-i]
			}
			if !yield(m, nil) {
				return
			}
		}
	}
}

// validate checks that exactly one body field is set.
func (m PostableMessage) validate() error {
	n := 0
	for _, set := range []bool{m.Text != "", m.Markdown != "", m.AST != nil, m.Card != nil, m.Native != nil} {
		if set {
			n++
		}
	}
	if n != 1 && !(n == 0 && len(m.Files) > 0) {
		return fmt.Errorf("chat: a PostableMessage needs exactly one of Text, Markdown, AST, Card or Native; %d are set", n)
	}
	return nil
}

// content returns the plain text and Markdown tree of m.
func (m PostableMessage) content() (string, *markdown.Root) {
	switch {
	case m.Markdown != "":
		root := markdown.Parse(m.Markdown)
		return markdown.PlainText(root), root
	case m.AST != nil:
		return markdown.PlainText(m.AST), m.AST
	case m.Card != nil:
		text := m.FallbackText
		if text == "" {
			text = card.FallbackText(m.Card)
		}
		return text, markdown.Doc(markdown.P(markdown.T(text)))
	case m.Native != nil:
		return m.FallbackText, markdown.Doc(markdown.P(markdown.T(m.FallbackText)))
	}
	return m.Text, markdown.Doc(markdown.P(markdown.T(m.Text)))
}

func threadStateKey(id string) string  { return "thread-state:" + id }
func channelStateKey(id string) string { return "channel-state:" + id }

func getState(ctx context.Context, s StateStore, key string, dst any) (bool, error) {
	raw, err := s.Get(ctx, key)
	if err != nil || raw == nil || string(raw) == "null" {
		return false, err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("chat: decoding %s: %w", key, err)
	}
	return true, nil
}

func setState(ctx context.Context, s StateStore, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.Set(ctx, key, data, threadStateTTL)
}

func mergeState(ctx context.Context, s StateStore, key string, fields map[string]any) error {
	merged := map[string]json.RawMessage{}
	if _, err := getState(ctx, s, key, &merged); err != nil {
		return err
	}
	for k, v := range fields {
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("chat: encoding state field %q: %w", k, err)
		}
		merged[k] = b
	}
	return setState(ctx, s, key, merged)
}
