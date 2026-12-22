// Package chattest provides an in-memory chat platform for testing bots.
//
// An Adapter records everything the bot posts, and Receive delivers
// messages to the bot as a platform webhook would:
//
//	a := chattest.New("test")
//	bot, _ := chat.New(ctx, chat.Config{Adapters: []chat.Adapter{a}, State: memory.New()})
//	bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
//		_, err := t.Post(ctx, chat.Text("hi"))
//		return err
//	})
//	a.Receive(ctx, "test:C1:T1", "@bot hello")
//	bot.Shutdown(ctx) // waits for the handler
//	a.Posts() // [{ThreadID: "test:C1:T1", Message: {Body: "hi"}}]
package chattest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// Adapter is an in-memory chat platform. Thread IDs have the form
// "<name>:<channel>:<thread>"; a thread whose channel starts with "D" is a
// direct conversation.
type Adapter struct {
	name string

	// BotName is the bot's user name; "bot" by default.
	BotName string
	// TraitsValue is returned by Traits.
	TraitsValue chat.Traits

	mu        sync.Mutex
	host      chat.Host
	seq       int
	posts     []Post
	edits     []Post
	deletes   []string
	reactions []string
	typing    []string
	history   map[string][]*chat.Message
	failures  []error
}

// Post is a message the bot posted or an edit it made.
type Post struct {
	ThreadID  string
	MessageID string
	Message   chat.PostableMessage
}

var _ chat.Adapter = (*Adapter)(nil)

// New returns an Adapter with the given name.
func New(name string) *Adapter {
	return &Adapter{name: name, BotName: "bot", history: map[string][]*chat.Message{}}
}

// Receive delivers a message from user "U1" to the bot, as a webhook would.
// It returns the message.
func (a *Adapter) Receive(ctx context.Context, threadID, text string) *chat.Message {
	return a.ReceiveFrom(ctx, threadID, chat.Author{UserID: "U1", UserName: "user", FullName: "A User"}, text)
}

// ReceiveFrom delivers a message from author to the bot.
func (a *Adapter) ReceiveFrom(ctx context.Context, threadID string, author chat.Author, text string) *chat.Message {
	a.mu.Lock()
	a.seq++
	id := fmt.Sprintf("m%d", a.seq)
	host := a.host
	a.mu.Unlock()
	m := a.message(id, threadID, author, text)
	a.mu.Lock()
	a.history[threadID] = append(a.history[threadID], m)
	a.mu.Unlock()
	// The Chat owns what it is given, so it gets its own copy.
	delivered := *m
	_ = host.ProcessMessage(ctx, a, threadID, &delivered) // a failure goes to Config.OnError
	return m
}

// Redeliver delivers a message again, as a platform retrying a webhook
// would.
func (a *Adapter) Redeliver(ctx context.Context, m *chat.Message) {
	a.mu.Lock()
	host := a.host
	a.mu.Unlock()
	delivered := *m
	_ = host.ProcessMessage(ctx, a, m.ThreadID, &delivered) // a failure goes to Config.OnError
}

// Host returns the Host the adapter was initialised with, to deliver other
// events.
func (a *Adapter) Host() chat.Host {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.host
}

// FailNext makes the platform refuse the bot's next posts and edits, one for
// each error. A nil error lets that call through.
func (a *Adapter) FailNext(errs ...error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failures = append(a.failures, errs...)
}

// Posts returns the messages the bot posted, in order.
func (a *Adapter) Posts() []Post {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Post(nil), a.posts...)
}

// Edits returns the edits the bot made, in order.
func (a *Adapter) Edits() []Post {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Post(nil), a.edits...)
}

// Deletes returns the IDs of the messages the bot deleted, in order.
func (a *Adapter) Deletes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.deletes...)
}

// Reactions returns the reactions the bot added and removed, as "+emoji" and
// "-emoji".
func (a *Adapter) Reactions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.reactions...)
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return a.name }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string { return a.BotName }

// BotUserID implements chat.Adapter.
func (a *Adapter) BotUserID() string { return "UBOT" }

// Traits implements chat.TraitsReporter.
func (a *Adapter) Traits() chat.Traits { return a.TraitsValue }

// Initialize implements chat.Adapter.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	return nil
}

// ServeHTTP implements chat.Adapter. The test platform has no webhooks.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "chattest has no webhooks; call Receive", http.StatusNotImplemented)
}

// ChannelID implements chat.Adapter.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	parts := strings.SplitN(threadID, ":", 3)
	if len(parts) < 2 || parts[0] != a.name {
		return "", fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, threadID)
	}
	return parts[0] + ":" + parts[1], nil
}

// IsDM implements chat.DMChecker.
func (a *Adapter) IsDM(threadID string) bool {
	parts := strings.SplitN(threadID, ":", 3)
	return len(parts) >= 2 && strings.HasPrefix(parts[1], "D")
}

// PostMessage implements chat.Adapter.
func (a *Adapter) PostMessage(_ context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.failure(); err != nil {
		return nil, err
	}
	a.seq++
	id := fmt.Sprintf("sent%d", a.seq)
	a.posts = append(a.posts, Post{ThreadID: threadID, MessageID: id, Message: m})
	return &chat.SentMessage{ID: id, ThreadID: threadID}, nil
}

// EditMessage implements chat.MessageEditor.
func (a *Adapter) EditMessage(_ context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.failure(); err != nil {
		return nil, err
	}
	a.edits = append(a.edits, Post{ThreadID: threadID, MessageID: messageID, Message: m})
	return &chat.SentMessage{ID: messageID, ThreadID: threadID}, nil
}

// DeleteMessage implements chat.MessageDeleter.
func (a *Adapter) DeleteMessage(_ context.Context, _, messageID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deletes = append(a.deletes, messageID)
	return nil
}

// AddReaction implements chat.Reactor.
func (a *Adapter) AddReaction(_ context.Context, _, _ string, e chat.Emoji) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reactions = append(a.reactions, "+"+string(e))
	return nil
}

// RemoveReaction implements chat.Reactor.
func (a *Adapter) RemoveReaction(_ context.Context, _, _ string, e chat.Emoji) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reactions = append(a.reactions, "-"+string(e))
	return nil
}

// FetchMessages implements chat.Adapter. It returns the received messages of
// the thread in one page.
func (a *Adapter) FetchMessages(_ context.Context, threadID string, _ chat.FetchOptions) (*chat.MessagePage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return &chat.MessagePage{Messages: append([]*chat.Message(nil), a.history[threadID]...)}, nil
}

// FetchThread implements chat.Adapter.
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	channel, err := a.ChannelID(threadID)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{ID: threadID, ChannelID: channel, IsDM: a.IsDM(threadID)}, nil
}

// StartTyping implements chat.TypingStarter.
func (a *Adapter) StartTyping(_ context.Context, threadID string, opts chat.TypingOptions) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.typing = append(a.typing, threadID+" "+opts.Status)
	return nil
}

// RenderMarkdown implements chat.Adapter.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return markdown.String(root) }

// failure takes the next error of FailNext. The caller holds a.mu.
func (a *Adapter) failure() error {
	if len(a.failures) == 0 {
		return nil
	}
	err := a.failures[0]
	a.failures = a.failures[1:]
	return err
}

func (a *Adapter) message(id, threadID string, author chat.Author, text string) *chat.Message {
	author.IsMe = author.UserID == a.BotUserID()
	root := markdown.Parse(text)
	return &chat.Message{
		ID:        id,
		ThreadID:  threadID,
		Text:      markdown.PlainText(root),
		Formatted: root,
		Author:    author,
		Metadata:  chat.MessageMetadata{DateSent: time.Now()},
	}
}
