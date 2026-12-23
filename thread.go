package chat

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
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

	current           *Message    // the message being handled, if any
	skipped           []*Message  // queued messages folded into this turn
	subscribedContext atomic.Bool // known to be subscribed
	wholeChannel      bool        // see Channel.asThread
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
func (t *Thread) Channel() *Channel {
	// The channel's ID alone may not say that it is a direct conversation.
	return &Channel{chat: t.chat, adapter: t.adapter, id: t.channelID, isDM: t.isDM}
}

// Skipped returns the messages that arrived while the previous handler ran
// and were folded into this turn by the Queue, Debounce or Burst strategy,
// oldest first. The message being handled is not among them.
func (t *Thread) Skipped() []*Message { return t.skipped }

// Post posts m in the thread.
//
// Some platforms split a long message or its files into several. When a
// later part fails, Post returns the last message that was sent together
// with the error; otherwise the message is nil when there is an error. The
// returned message has the part that was sent as its content if the adapter
// says which that is, even if that is nothing, and otherwise all of m.
func (t *Thread) Post(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	return traced(ctx, t.chat, "chat.thread.post", t.adapter, func(ctx context.Context) (*PostedMessage, error) {
		return t.post(ctx, m)
	})
}

func (t *Thread) post(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	m, err := t.prepare(ctx, m)
	if err != nil {
		return nil, err
	}
	sent, err := t.adapter.PostMessage(ctx, t.id, m)
	t.finishTyping(ctx, nil)
	return t.sent(ctx, sent, m, nil, err)
}

// Stream posts a reply whose text arrives in chunks, such as tokens from a
// language model. Adapters with native streaming (Slack) stream it; others
// post a placeholder and edit it as text arrives.
//
// The stream ends when chunks ends or yields an error. Cancelling ctx, which
// AbortTurn does to a handler's context, ends it at once, even while chunks
// is waiting for the next one. chunks runs in a goroutine of its own, which
// then ends at its next yield, so after a cancelled Stream do not touch what
// chunks writes to; a model client called with ctx stops waiting by itself.
// A panic in chunks ends the stream with a *PanicError.
//
// When a stream fails after some of it was posted, what arrived stays in the
// thread and Stream returns that message together with the error. A stream
// that ends without any text may leave no message in the thread; the one
// Stream returns then has no ID.
func (t *Thread) Stream(ctx context.Context, chunks iter.Seq2[StreamChunk, error], opts StreamOptions) (*PostedMessage, error) {
	return traced(ctx, t.chat, "chat.thread.post", t.adapter, func(ctx context.Context) (*PostedMessage, error) {
		return t.stream(ctx, chunks, opts)
	})
}

func (t *Thread) stream(ctx context.Context, chunks iter.Seq2[StreamChunk, error], opts StreamOptions) (*PostedMessage, error) {
	if opts.UpdateInterval <= 0 {
		opts.UpdateInterval = t.chat.cfg.StreamingUpdateInterval
	}
	if opts.Placeholder == nil {
		opts.Placeholder = t.chat.cfg.StreamingPlaceholder
	}
	if t.current != nil {
		// The adapter may need to know whom the stream answers, whatever
		// context the handler streams under.
		ctx = context.WithValue(ctx, messageKey{}, t.current)
	}
	if !t.chat.traits(t.adapter).ReasoningChunks {
		chunks = withoutReasoning(chunks)
	}
	var text strings.Builder // what the adapter was given
	tapped := func(yield func(StreamChunk, error) bool) {
		for c, err := range t.chat.untilDone(ctx, chunks) {
			if err == nil {
				text.WriteString(c.Markdown)
			}
			if !yield(c, err) {
				return
			}
		}
	}
	if s, ok := t.adapter.(Streamer); ok {
		sent, err := s.Stream(ctx, t.id, tapped, opts)
		if sent != nil {
			t.finishTyping(ctx, opts.Platform)
			return t.posted(ctx, sent, PostableMessage{Body: MarkdownBody(text.String()), AIGenerated: opts.AIGenerated, FeedbackButtons: opts.FeedbackButtons}, nil), err
		}
		if err != nil {
			t.finishTyping(ctx, opts.Platform)
			return nil, err
		}
	}
	sent, m, err := t.fallbackStream(ctx, tapped, opts)
	t.finishTyping(ctx, opts.Platform)
	if sent == nil {
		return nil, err
	}
	return t.posted(ctx, sent, m, nil), err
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
	m, err := t.prepare(ctx, m)
	if err != nil {
		return nil, err
	}
	sent, err := r.Reply(ctx, t.id, target.ID, m)
	t.finishTyping(ctx, nil)
	return t.sent(ctx, sent, m, target, err)
}

// PostEphemeral posts m so that only the user sees it. On platforms without
// such messages it returns an error wrapping ErrNotSupported, unless opts asks
// for a direct message instead.
func (t *Thread) PostEphemeral(ctx context.Context, userID string, m PostableMessage, opts EphemeralOptions) (*EphemeralMessage, error) {
	m, err := m.normalize()
	if err != nil {
		return nil, err
	}
	if p, ok := t.adapter.(EphemeralPoster); ok {
		if m, err = t.prepare(ctx, m); err != nil {
			return nil, err
		}
		sent, err := p.PostEphemeral(ctx, t.id, userID, m)
		t.finishTyping(ctx, nil)
		return ephemeral(sent, false), err
	}
	opener, ok := t.adapter.(DMOpener)
	if !opts.FallbackToDM || !ok {
		return nil, NotSupported(t.adapter.Name(), "ephemeral messages")
	}
	dm, err := opener.OpenDM(ctx, userID)
	if err != nil {
		return nil, err
	}
	// A press in the new conversation may come from any thread in it.
	scope := callbackScope{ID: dm, Type: "channel"}
	if scope.ID, err = t.adapter.ChannelID(dm); err != nil {
		return nil, err
	}
	if m, err = t.chat.withCallbacks(ctx, m, scope, 0); err != nil {
		return nil, err
	}
	sent, err := t.adapter.PostMessage(ctx, dm, m)
	// It is a message like any other there, so it is recorded like one.
	_, err = t.chat.newThread(ctx, t.adapter, dm, nil).sent(ctx, sent, m, nil, err)
	return ephemeral(sent, true), err
}

// EphemeralOptions changes how Thread.PostEphemeral posts.
type EphemeralOptions struct {
	// FallbackToDM sends a direct message where the platform has no ephemeral
	// messages.
	FallbackToDM bool
}

// EphemeralMessage is a message that only one user sees.
type EphemeralMessage struct {
	SentMessage
	// UsedDM reports that it was sent as a direct message, in the thread
	// ThreadID.
	UsedDM bool
}

func ephemeral(sent *SentMessage, usedDM bool) *EphemeralMessage {
	if sent == nil {
		return nil
	}
	return &EphemeralMessage{SentMessage: *sent, UsedDM: usedDM}
}

// Schedule delivers m at the given time. It returns an error wrapping
// ErrNotSupported on platforms without scheduled messages.
func (t *Thread) Schedule(ctx context.Context, m PostableMessage, at time.Time) (*ScheduledMessage, error) {
	s, ok := t.adapter.(Scheduler)
	if !ok {
		return nil, NotSupported(t.adapter.Name(), "scheduled messages")
	}
	m, err := m.normalize()
	if err != nil {
		return nil, err
	}
	m, err = t.chat.withCallbacks(ctx, m, t.callbackScope(), time.Until(at))
	if err != nil {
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
	t.subscribedContext.Store(false)
	return t.chat.state.Unsubscribe(ctx, t.id)
}

// IsSubscribed reports whether the thread is subscribed.
func (t *Thread) IsSubscribed(ctx context.Context) (bool, error) {
	if t.subscribedContext.Load() {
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
// keeps the others. Concurrent calls do not lose each other's fields.
func (t *Thread) MergeState(ctx context.Context, fields map[string]any) error {
	return mergeState(ctx, t.chat.state, threadStateKey(t.id), fields)
}

// StartTyping shows a typing indicator, with a status such as "Searching…"
// where the platform shows one. The next post clears it. On platforms
// without an indicator it does nothing.
func (t *Thread) StartTyping(ctx context.Context, status string) error {
	s, ok := t.adapter.(TypingStarter)
	if !ok {
		return nil
	}
	opts := TypingOptions{Status: status}
	if t.current != nil {
		opts.MessageID, opts.InitiatorUserID = t.current.ID, t.current.Author.UserID
	}
	if err := s.StartTyping(ctx, t.id, opts); err != nil {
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
// platform. Slack, Discord and Google Chat have one; elsewhere it is
// "<@userID>", which is shown as it is.
func (t *Thread) MentionUser(userID string) string {
	if m, ok := t.adapter.(Mentioner); ok {
		return m.MentionUser(userID)
	}
	return "<@" + userID + ">"
}

// Messages iterates over the thread's messages, newest first, fetching pages
// as the loop goes.
func (t *Thread) Messages(ctx context.Context) iter.Seq2[*Message, error] {
	return t.messages(ctx, FetchOptions{Direction: Backward}, t.adapter.FetchMessages)
}

// AllMessages iterates over the thread's messages, oldest first.
func (t *Thread) AllMessages(ctx context.Context) iter.Seq2[*Message, error] {
	return t.messages(ctx, FetchOptions{Direction: Forward, Limit: 100}, t.adapter.FetchMessages)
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
	return t.historyPage(ctx, page, opts)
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
		if msgs, err = t.storedHistory(ctx); err != nil {
			return err
		}
		msgs = msgs[max(0, len(msgs)-50):]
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

// Edit replaces the message's content. It returns an error wrapping
// ErrNotSupported on platforms where messages cannot be edited.
func (p *PostedMessage) Edit(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	m, err := p.thread.prepare(ctx, m)
	if err != nil {
		return nil, err
	}
	sent, err := editMessage(ctx, p.thread.adapter, p.ThreadID, p.ID, m)
	if err != nil {
		return nil, err
	}
	threadID, id := afterEdit(sent, p.ThreadID, p.ID)
	edited := p.thread.sentMessage(&SentMessage{ID: id, ThreadID: threadID}, m, p.ReplyTo)
	edited.Metadata = MessageMetadata{DateSent: p.Metadata.DateSent, Edited: true, EditedAt: time.Now()}
	if id != p.ID {
		// The edit is a message of its own, in place of the one before.
		p.thread.forget(ctx, &p.Message)
		p.thread.record(ctx, edited)
	}
	return &PostedMessage{Message: *edited, thread: p.thread}, nil
}

// Delete deletes the message. It returns an error wrapping ErrNotSupported
// on platforms where messages cannot be deleted.
func (p *PostedMessage) Delete(ctx context.Context) error {
	if err := deleteMessage(ctx, p.thread.adapter, p.ThreadID, p.ID); err != nil {
		return err
	}
	p.thread.forget(ctx, &p.Message)
	return nil
}

// AddReaction adds the bot's reaction. It returns an error wrapping
// ErrNotSupported on platforms without reactions.
func (p *PostedMessage) AddReaction(ctx context.Context, e Emoji) error {
	r, ok := p.thread.adapter.(Reactor)
	if !ok {
		return NotSupported(p.thread.adapter.Name(), "reactions")
	}
	return r.AddReaction(ctx, p.ThreadID, p.ID, e)
}

// RemoveReaction removes the bot's reaction.
func (p *PostedMessage) RemoveReaction(ctx context.Context, e Emoji) error {
	r, ok := p.thread.adapter.(Reactor)
	if !ok {
		return NotSupported(p.thread.adapter.Name(), "reactions")
	}
	return r.RemoveReaction(ctx, p.ThreadID, p.ID, e)
}

// Posted wraps a message from the thread so the bot can edit or delete it,
// such as one restored from JSON.
func (t *Thread) Posted(m *Message) *PostedMessage {
	p := &PostedMessage{Message: *m, thread: t}
	p.ThreadID = cmp.Or(m.ThreadID, t.id)
	return p
}

// prepare checks m and makes the callbacks of its buttons work.
func (t *Thread) prepare(ctx context.Context, m PostableMessage) (PostableMessage, error) {
	m, err := m.normalize()
	if err != nil {
		return m, err
	}
	return t.chat.withCallbacks(ctx, m, t.callbackScope(), 0)
}

func (t *Thread) callbackScope() callbackScope {
	// Chat.Thread also takes the ID of a channel, to post at its top level.
	// Slack's may end with the colon that a thread's timestamp follows.
	topLevel := strings.TrimSuffix(t.id, ":") == t.channelID
	if t.wholeChannel || t.isDM || topLevel {
		// Pressing the button names the thread the message is in or starts,
		// which the ID of a channel or an opened direct conversation lacks.
		return callbackScope{ID: t.channelID, Type: "channel"}
	}
	return callbackScope{ID: t.id, Type: "thread"}
}

// sent returns what the adapter's send of m came to. What a failed send
// delivered is recorded in the history only when the adapter knows it.
func (t *Thread) sent(ctx context.Context, sent *SentMessage, m PostableMessage, replyTo *Message, err error) (*PostedMessage, error) {
	switch {
	case sent == nil:
		return nil, err
	case err != nil && (sent.Delivered == nil || *sent.Delivered == ""):
		return &PostedMessage{Message: *t.sentMessage(sent, m, replyTo), thread: t}, err
	}
	return t.posted(ctx, sent, m, replyTo), err
}

// posted builds the PostedMessage for a sent message and records it in the
// thread's history when the Chat keeps one.
func (t *Thread) posted(ctx context.Context, sent *SentMessage, m PostableMessage, replyTo *Message) *PostedMessage {
	msg := t.sentMessage(sent, m, replyTo)
	// A stream without text, or one of which none arrived.
	unsent := (sent.ID == "" || sent.Delivered != nil) && strings.TrimSpace(msg.Text) == ""
	if !unsent {
		t.record(ctx, msg)
	}
	return &PostedMessage{Message: *msg, thread: t}
}

// record adds a message the bot sent to the history of the thread and, like
// an incoming one, of its channel.
func (t *Thread) record(ctx context.Context, m *Message) {
	t.changeHistory(ctx, m, t.chat.appendHistory)
}

// forget leaves a message that no longer exists out of the same histories.
func (t *Thread) forget(ctx context.Context, m *Message) {
	t.changeHistory(ctx, m, t.chat.forgetMessage)
}

// changeHistory calls change with m for the histories of the thread and its
// channel, when the Chat keeps them, and for that of m's own thread, which a
// post at the top level of a channel starts. What they record has happened by
// then, so a failure goes to Config.OnError: returning it would invite the
// caller to try again.
func (t *Thread) changeHistory(ctx context.Context, m *Message, change func(ctx context.Context, id string, m *Message) error) {
	if !t.chat.traits(t.adapter).PersistThreadHistory {
		return
	}
	var ids []string
	for _, id := range []string{t.id, m.ThreadID, t.channelID} {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		// The caller's deadline was for the platform, not for this.
		if err := change(context.WithoutCancel(ctx), id, m); err != nil {
			t.chat.reportError(ctx, err)
			return // the store is down
		}
	}
}

func (t *Thread) sentMessage(sent *SentMessage, m PostableMessage, replyTo *Message) *Message {
	threadID := sent.ThreadID
	if threadID == "" {
		threadID = t.id
	}
	if sent.Delivered != nil {
		m = Markdown(*sent.Delivered)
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

// finishTyping clears the typing indicator that StartTyping showed, after a
// post or a stream with the given options. A failure goes to Config.OnError,
// as for posted.
func (t *Thread) finishTyping(ctx context.Context, opts PlatformOptions) {
	if !t.typing.Swap(false) {
		return
	}
	s, ok := t.adapter.(TypingStopper)
	if !ok {
		return
	}
	if err := s.StopTyping(context.WithoutCancel(ctx), t.id, opts); err != nil {
		t.chat.reportError(ctx, fmt.Errorf("chat: clearing the typing indicator of %s: %w", t.id, err))
	}
}

func editMessage(ctx context.Context, a Adapter, threadID, messageID string, m PostableMessage) (*SentMessage, error) {
	e, ok := a.(MessageEditor)
	if !ok {
		return nil, NotSupported(a.Name(), "editing messages")
	}
	return e.EditMessage(ctx, threadID, messageID, m)
}

func deleteMessage(ctx context.Context, a Adapter, threadID, messageID string) error {
	d, ok := a.(MessageDeleter)
	if !ok {
		return NotSupported(a.Name(), "deleting messages")
	}
	return d.DeleteMessage(ctx, threadID, messageID)
}

// afterEdit returns the thread and ID of a message after an edit that
// returned sent. They belong together: a platform that gives the message a new
// ID may only know that ID in the thread it names with it.
func afterEdit(sent *SentMessage, threadID, id string) (newThreadID, newID string) {
	if sent == nil || sent.ID == "" {
		return threadID, id
	}
	return cmp.Or(sent.ThreadID, threadID), sent.ID
}

// normalize returns m without a body that says nothing, such as a CardBody
// with a nil Card, or an error if that leaves nothing to send.
func (m PostableMessage) normalize() (PostableMessage, error) {
	empty := false
	switch b := m.Body.(type) {
	case nil:
		empty = true
	case TextBody:
		empty = b == ""
	case MarkdownBody:
		empty = b == ""
	case ASTBody:
		empty = b.Root == nil
	case CardBody:
		empty = b.Card == nil
	case NativeBody:
		empty = b.Message == nil
	}
	if !empty {
		return m, nil
	}
	if len(m.Files) == 0 && len(m.Attachments) == 0 {
		return m, errors.New("chat: a PostableMessage needs a Body, Files or Attachments")
	}
	m.Body = nil
	return m, nil
}

// content returns the plain text and Markdown tree of m.
func (m PostableMessage) content() (string, *markdown.Root) {
	var text string
	switch b := m.Body.(type) {
	case MarkdownBody:
		root := markdown.Parse(string(b))
		return markdown.PlainText(root), root
	case ASTBody:
		return markdown.PlainText(b.Root), b.Root
	case CardBody:
		text = cmp.Or(b.FallbackText, card.FallbackText(b.Card))
	case NativeBody:
		text = b.FallbackText
	case TextBody:
		text = string(b)
	}
	return text, markdown.Doc(markdown.P(markdown.T(text)))
}

// How MergeState locks the state it changes.
const (
	mergeLockTTL     = 5 * time.Second
	mergeRetryPeriod = 10 * time.Millisecond
)

func threadStateKey(id string) string  { return "thread-state:" + id }
func channelStateKey(id string) string { return "channel-state:" + id }

func getState(ctx context.Context, s ValueStore, key string, dst any) (bool, error) {
	raw, err := s.Get(ctx, key)
	if err != nil {
		return false, err
	}
	return decodeState(key, raw, dst)
}

// insistState is getState for what an event depends on, as insist is for other
// calls.
func insistState(ctx context.Context, c *Chat, key string, dst any) (bool, error) {
	raw, err := insist(ctx, c, func() (json.RawMessage, error) { return c.state.Get(ctx, key) })
	if err != nil {
		return false, err
	}
	return decodeState(key, raw, dst)
}

func decodeState(key string, raw json.RawMessage, dst any) (bool, error) {
	if raw == nil || string(raw) == "null" {
		return false, nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("chat: decoding %s: %w", key, err)
	}
	return true, nil
}

func setState(ctx context.Context, s ValueStore, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.Set(ctx, key, data, threadStateTTL)
}

// mergeState changes fields of the object stored under key. A short lock in
// the state store keeps two callers, in this process or another, from
// overwriting each other's fields.
func mergeState(ctx context.Context, s StateStore, key string, fields map[string]any) (err error) {
	encoded := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("chat: encoding state field %q: %w", k, err)
		}
		encoded[k] = b
	}
	var lock *Lock
	for {
		if lock, err = s.AcquireLock(ctx, "merge:"+key, mergeLockTTL); err != nil {
			return err
		}
		if lock != nil {
			break
		}
		if err := sleep(ctx, mergeRetryPeriod); err != nil {
			return err
		}
	}
	defer func() { err = errors.Join(err, s.ReleaseLock(context.WithoutCancel(ctx), lock)) }()
	merged := map[string]json.RawMessage{}
	if _, err := getState(ctx, s, key, &merged); err != nil {
		return err
	}
	maps.Copy(merged, encoded)
	return setState(ctx, s, key, merged)
}
