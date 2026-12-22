// Package whatsapp connects a chat.Chat to WhatsApp through Meta's
// WhatsApp Business Cloud API.
//
// The Adapter receives Meta's webhooks as an http.Handler, checking the
// signature on each, and sends through the Graph API. Every WhatsApp
// conversation is a direct conversation between the business number and
// one user, so a thread is that pair.
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{whatsapp.New(whatsapp.Config{
//			AccessToken:   os.Getenv("WHATSAPP_ACCESS_TOKEN"),
//			AppSecret:     os.Getenv("WHATSAPP_APP_SECRET"),
//			PhoneNumberID: os.Getenv("WHATSAPP_PHONE_NUMBER_ID"),
//			VerifyToken:   os.Getenv("WHATSAPP_VERIFY_TOKEN"),
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/webhooks/whatsapp", bot.Webhook("whatsapp"))
//
// WhatsApp cannot edit or delete messages or return message history. The
// Chat records each thread's messages instead (Traits.PersistThreadHistory),
// and replies stream by being sent once complete. A business may only
// message a user within 24 hours of the user's last message; outside that
// window, send a Template.
package whatsapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/graph"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// AccessToken is a system user access token with the
	// whatsapp_business_messaging permission. Required.
	AccessToken string

	// AppSecret is the Meta app's secret, which signs webhooks. Required.
	AppSecret string

	// PhoneNumberID is the ID of the business phone number the bot sends
	// from when no inbound message says otherwise. Required.
	PhoneNumberID string

	// VerifyToken is the token entered in the app's webhook settings, which
	// Meta sends back when it subscribes the webhook. Required.
	VerifyToken string

	// UserName is the bot's name. Empty means "whatsapp-bot".
	UserName string

	// OnStatus, if set, receives the delivery statuses of sent messages
	// ("sent", "delivered", "read", "failed"), with the ID of the business
	// number that sent them. It runs in the background after the webhook is
	// acknowledged; its error goes to the Chat's OnError.
	OnStatus func(ctx context.Context, phoneNumberID string, s Status) error

	// APIURL is the Graph API host. Empty means https://graph.facebook.com.
	APIURL string

	// APIVersion is the Graph API version. Empty means v25.0.
	APIVersion string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with
	// a 30 second timeout.
	HTTPClient *http.Client

	// Emoji translates reactions and emoji placeholders. Nil means the
	// well-known emoji.
	Emoji *chat.EmojiResolver
}

// Defaults of Config.
const (
	DefaultAPIURL     = "https://graph.facebook.com"
	DefaultAPIVersion = "v25.0"
)

// Adapter is the WhatsApp chat.Adapter. Create one with New.
type Adapter struct {
	cfg   Config
	graph *graph.Client
	emoji *chat.EmojiResolver

	mu       sync.RWMutex
	host     chat.Host
	userName string
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.TraitsReporter       = (*Adapter)(nil)
	_ chat.Streamer             = (*Adapter)(nil)
	_ chat.Replier              = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.ReadMarker           = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns a WhatsApp adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	apiURL := strings.TrimSuffix(cfg.APIURL, "/")
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	version := cfg.APIVersion
	if version == "" {
		version = DefaultAPIVersion
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	return &Adapter{
		cfg:      cfg,
		graph:    &graph.Client{Adapter: "whatsapp", BaseURL: apiURL + "/" + version, Token: cfg.AccessToken, HTTP: httpClient},
		emoji:    emoji,
		userName: cfg.UserName,
	}
}

// Name returns "whatsapp".
func (a *Adapter) Name() string { return "whatsapp" }

// UserName returns the bot's name.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID returns the business phone number ID, which stands for the bot.
func (a *Adapter) BotUserID() string { return a.cfg.PhoneNumberID }

// Traits reports that a WhatsApp conversation is one channel, handled one
// message at a time, whose history the Chat must record.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{LockScope: chat.LockChannel, PersistThreadHistory: true}
}

// Initialize checks the configuration and connects the adapter to host.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	for _, field := range []struct{ name, value string }{
		{"AccessToken", a.cfg.AccessToken},
		{"AppSecret", a.cfg.AppSecret},
		{"PhoneNumberID", a.cfg.PhoneNumberID},
		{"VerifyToken", a.cfg.VerifyToken},
	} {
		if field.value == "" {
			return fmt.Errorf("whatsapp: Config.%s is required", field.name)
		}
	}
	if !isDigits(a.cfg.PhoneNumberID) {
		return fmt.Errorf("whatsapp: Config.PhoneNumberID %q is not a phone number ID", a.cfg.PhoneNumberID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	if a.userName == "" {
		a.userName = "whatsapp-bot"
	}
	return nil
}

// ChannelID returns threadID: a WhatsApp conversation is its own channel.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return "", err
	}
	return threadID, nil
}

// IsDM reports true: every WhatsApp conversation is direct.
func (a *Adapter) IsDM(string) bool { return true }

// RenderMarkdown renders Markdown as WhatsApp markup.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return RenderMarkdown(root) }

// OpenDM returns the thread ID of the conversation between the configured
// business number and the user, a phone number in international format
// without "+" or a business-scoped user ID. An identifier the user has
// written from before leads to their existing conversation, even after a
// change of number. A number its user has left returns an error wrapping
// ErrNumberRetired, since it may belong to someone else now. WhatsApp only
// delivers free-form messages within 24 hours of the user's last message;
// start other conversations with SendTemplate.
func (a *Adapter) OpenDM(ctx context.Context, userID string) (string, error) {
	if userID == "" || strings.Contains(userID, ":") {
		return "", fmt.Errorf("whatsapp: invalid user ID %q: %w", userID, chat.ErrInvalidThreadID)
	}
	if host, err := a.hostOf(); err == nil {
		s := host.State()
		raw, err := s.Get(ctx, identityKey("alias", a.cfg.PhoneNumberID, userID))
		if err != nil {
			return "", fmt.Errorf("whatsapp: reading the alias of %s: %w", userID, err)
		}
		if raw != nil {
			if err := json.Unmarshal(raw, &userID); err != nil {
				return "", fmt.Errorf("whatsapp: decoding the alias of %s: %w", userID, err)
			}
		} else if retired, err := s.Get(ctx, identityKey("retired", a.cfg.PhoneNumberID, userID)); err != nil {
			return "", fmt.Errorf("whatsapp: reading %s: %w", userID, err)
		} else if retired != nil {
			return "", fmt.Errorf("whatsapp: %s: %w", userID, ErrNumberRetired)
		}
	}
	return ThreadID{PhoneNumberID: a.cfg.PhoneNumberID, UserID: userID}.String(), nil
}

// FetchThread describes the conversation from its ID.
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   threadID,
		ChannelName: "WhatsApp: " + t.UserID,
		Visibility:  chat.VisibilityPrivate,
		IsDM:        true,
		Metadata:    map[string]any{"phoneNumberId": t.PhoneNumberID, "userWaId": t.UserID},
	}, nil
}

// FetchMessages returns an empty page: the Cloud API has no message
// history. The Chat reads the history it recorded instead.
func (a *Adapter) FetchMessages(_ context.Context, threadID string, _ chat.FetchOptions) (*chat.MessagePage, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return nil, err
	}
	return &chat.MessagePage{}, nil
}

// EditMessage returns an error wrapping chat.ErrNotSupported: WhatsApp
// messages cannot be edited.
func (a *Adapter) EditMessage(context.Context, string, string, chat.PostableMessage) (*chat.SentMessage, error) {
	return nil, chat.NotSupported("whatsapp", "editing messages")
}

// DeleteMessage returns an error wrapping chat.ErrNotSupported: the Cloud
// API cannot delete messages.
func (a *Adapter) DeleteMessage(context.Context, string, string) error {
	return chat.NotSupported("whatsapp", "deleting messages")
}

// ThreadID identifies a WhatsApp conversation: a business phone number and
// a user. Its string form is "whatsapp:{phone number ID}:{user ID}".
type ThreadID struct {
	// PhoneNumberID is the ID of the business phone number.
	PhoneNumberID string
	// UserID is the user's phone number (their WhatsApp ID), or their
	// business-scoped user ID when they hide their number.
	UserID string
}

// String encodes the thread ID.
func (t ThreadID) String() string { return "whatsapp:" + t.PhoneNumberID + ":" + t.UserID }

// DecodeThreadID decodes a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	rest, ok := strings.CutPrefix(id, "whatsapp:")
	phone, user, ok2 := strings.Cut(rest, ":")
	if !ok || !ok2 || phone == "" || user == "" || strings.Contains(user, ":") {
		return ThreadID{}, fmt.Errorf("whatsapp: %q: %w", id, chat.ErrInvalidThreadID)
	}
	return ThreadID{PhoneNumberID: phone, UserID: user}, nil
}

// outboundThread decodes a thread to send to. Its phone number ID becomes
// part of a Graph API path, so it must be numeric.
func outboundThread(id string) (ThreadID, error) {
	t, err := DecodeThreadID(id)
	if err != nil {
		return ThreadID{}, err
	}
	if !isDigits(t.PhoneNumberID) {
		return ThreadID{}, fmt.Errorf("whatsapp: phone number ID %q of %q is not numeric: %w", t.PhoneNumberID, id, chat.ErrInvalidThreadID)
	}
	return t, nil
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errNotInitialized
	}
	return a.host, nil
}

var errNotInitialized = errors.New("whatsapp: adapter is not initialized")

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
