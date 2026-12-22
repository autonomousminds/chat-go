// Package web connects a chat.Chat to a chat UI in the browser.
//
// The browser posts the conversation to the Adapter, an http.Handler; the
// bot's handlers run during that request and their replies stream back in
// its response as server-sent events. The Adapter speaks the AI SDK's UI
// message stream protocol, so useChat from @ai-sdk/react, @ai-sdk/vue and
// @ai-sdk/svelte works against it, or AG-UI for TanStack AI and other
// AG-UI clients.
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{web.New(web.Config{
//			UserName: "mybot",
//			User: func(r *http.Request) (*web.User, error) {
//				s, err := sessions.Get(r) // the app's own sign-in
//				if err != nil || s == nil {
//					return nil, err
//				}
//				return &web.User{ID: s.UserID, Name: s.Name}, nil
//			},
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	bot.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
//		_, err := th.Post(ctx, chat.Markdown("You said: "+m.Text))
//		return err
//	})
//	http.Handle("POST /api/chat", bot.Webhook("web"))
//
// Config.User is the security boundary: requests come straight from
// browsers, so the app identifies the caller itself.
//
// Each client conversation is a direct-message thread,
// "web:{userID}:{conversationID}". Only the newest user message of a
// request is read; the request's earlier messages are the browser's to
// forge, so the Chat records each thread's history in its state store
// instead (Traits.PersistThreadHistory). Text is Markdown. Posting, editing
// a card and streaming work only while the request that delivered the
// message is open: pass the handler's ctx through. Cards stream as
// data-card parts; a button press or select change comes back as an action
// request and runs the action handlers, after the Adapter has checked it
// against the controls of the card it sent.
package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// UserName is the bot's name, the author of its messages. Required.
	UserName string
	// User identifies the person making a request, from the app's own
	// sign-in. It returns nil, nil for a request from no one signed in,
	// which is answered 401. Required.
	User func(r *http.Request) (*User, error)
	// Protocol is the wire protocol; the default is AISDK.
	Protocol Protocol
	// ThreadID derives a thread ID from the user and the client's
	// conversation ID. The default, "web:{userID}:{conversationID}", gives
	// each conversation its own thread. An ID must begin with "web:" for
	// the Chat to find the Adapter.
	ThreadID func(u User, conversationID string) string
	// NoHistory stops the Chat recording each thread's messages. Handlers
	// then see only the message being handled, since the web has no
	// history to fetch.
	NoHistory bool
	// ErrorMessage turns a handler's error into the text the client is
	// shown. The default shows a generic message, since an error's own
	// text can carry internal details.
	ErrorMessage func(err error) string
	// MaxBodyBytes limits the size of a request; the default is 10 MiB.
	MaxBodyBytes int64
}

// User is the person making a request.
type User struct {
	// ID identifies the user. It must not contain ':'.
	ID string
	// Name is the user's display name; ID when empty.
	Name string
}

// Protocol is the wire protocol between the Adapter and the browser.
type Protocol string

// Protocols.
const (
	// AISDK is the AI SDK's UI message stream protocol, for useChat.
	AISDK Protocol = "ai-sdk"
	// AGUI is the AG-UI protocol, for TanStack AI and other AG-UI clients.
	AGUI Protocol = "ag-ui"
)

// DefaultMaxBodyBytes is the default limit on the size of a request.
const DefaultMaxBodyBytes = 10 << 20

// Adapter is a chat.Adapter for a chat UI in the browser.
type Adapter struct {
	cfg      Config
	protocol protocol
	host     chat.Host
	emoji    *chat.EmojiResolver
}

// New returns an Adapter. Initialize checks cfg.
func New(cfg Config) *Adapter {
	if cfg.Protocol == "" {
		cfg.Protocol = AISDK
	}
	if cfg.ThreadID == nil {
		cfg.ThreadID = func(u User, conversationID string) string {
			return ThreadID{UserID: u.ID, ConversationID: conversationID}.String()
		}
	}
	if cfg.ErrorMessage == nil {
		cfg.ErrorMessage = defaultErrorMessage
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	return &Adapter{cfg: cfg, protocol: protocols[cfg.Protocol], emoji: chat.NewEmojiResolver(nil)}
}

// Name returns "web".
func (a *Adapter) Name() string { return "web" }

// UserName returns Config.UserName.
func (a *Adapter) UserName() string { return a.cfg.UserName }

// BotUserID returns Config.UserName, which stands for the bot on the web.
func (a *Adapter) BotUserID() string { return a.cfg.UserName }

// Traits reports that the Chat records history, that a message cannot wait
// in a queue for a request that has ended, and that streams show
// reasoning.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{PersistThreadHistory: !a.cfg.NoHistory, NoQueuedMessages: true, ReasoningChunks: true}
}

// Initialize checks the configuration and connects the adapter to host.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	switch {
	case a.cfg.UserName == "":
		return errors.New("web: Config.UserName is required")
	case a.cfg.User == nil:
		return errors.New("web: Config.User is required: it identifies the person making each request")
	case a.protocol == nil:
		return fmt.Errorf("web: unknown protocol %q; use web.AISDK or web.AGUI", a.cfg.Protocol)
	}
	a.host = host
	return nil
}

// ThreadID identifies a web conversation.
type ThreadID struct {
	UserID         string
	ConversationID string
}

// String encodes the thread ID as "web:{userID}:{conversationID}".
func (t ThreadID) String() string { return "web:" + t.UserID + ":" + t.ConversationID }

// DecodeThreadID decodes a thread ID made by ThreadID.String. It returns an
// error wrapping chat.ErrInvalidThreadID for any other.
func DecodeThreadID(id string) (ThreadID, error) {
	rest, ok := strings.CutPrefix(id, "web:")
	user, conversation, found := strings.Cut(rest, ":")
	if !ok || !found || user == "" || conversation == "" {
		return ThreadID{}, fmt.Errorf("%w: %q is not a web thread", chat.ErrInvalidThreadID, id)
	}
	return ThreadID{UserID: user, ConversationID: conversation}, nil
}

// ChannelID returns threadID: each conversation is its own channel, which
// keeps one conversation's history out of another's.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	// Config.ThreadID is free to choose what follows the prefix.
	if rest, ok := strings.CutPrefix(threadID, "web:"); !ok || rest == "" {
		return "", fmt.Errorf("%w: %q is not a web thread", chat.ErrInvalidThreadID, threadID)
	}
	return threadID, nil
}

// IsDM reports true: every web conversation is between the bot and one
// person.
func (a *Adapter) IsDM(string) bool { return true }

// FetchThread describes a conversation.
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{ID: threadID, ChannelID: channelID, IsDM: true, Metadata: map[string]any{}}, nil
}

// FetchMessages returns no messages: the web keeps no history but the
// Chat's own record of it.
func (a *Adapter) FetchMessages(_ context.Context, threadID string, _ chat.FetchOptions) (*chat.MessagePage, error) {
	if _, err := a.ChannelID(threadID); err != nil {
		return nil, err
	}
	return &chat.MessagePage{}, nil
}

// RenderMarkdown returns root as Markdown, which the browser renders.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return markdown.String(root) }

// StartTyping does nothing: the client shows that a reply is coming while
// its response streams.
func (a *Adapter) StartTyping(context.Context, string, chat.TypingOptions) error { return nil }

// DeleteMessage returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) DeleteMessage(context.Context, string, string) error {
	return chat.NotSupported("web", "deleting messages")
}

// AddReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) AddReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("web", "reactions")
}

// RemoveReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) RemoveReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("web", "reactions")
}

func defaultErrorMessage(err error) string {
	if errors.Is(err, chat.ErrLocked) {
		return "A reply in this conversation is still being written. Try again when it has finished."
	}
	return "Something went wrong."
}
