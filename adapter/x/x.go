// Package x connects a chat.Chat to X (formerly Twitter): public posts that
// mention the bot, and direct messages.
//
// The Adapter receives the X Activity API's webhooks as an http.Handler,
// answering X's challenge-response check (CRC) and checking the signature of
// every delivery, and calls the X API v2 with an OAuth 2.0 user token.
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{x.New(x.Config{
//			ConsumerSecret: os.Getenv("X_CONSUMER_SECRET"),
//			ClientID:       os.Getenv("X_CLIENT_ID"),
//			RefreshToken:   os.Getenv("X_REFRESH_TOKEN"),
//			EncryptionKey:  os.Getenv("X_ENCRYPTION_KEY"),
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/webhooks/x", bot.Webhook("x"))
//
// A thread is either a post conversation, "x:post:{conversationID}", or a
// direct-message conversation with one person, "x:dm:{userID}": X's DM
// webhooks carry no conversation ID, so DMs are keyed by the other person.
// Replies in a post thread answer the latest mention, then chain under the
// bot's own previous reply. Top-level posts go to the channel "x:public".
//
// X shows plain text only, so Markdown and cards are flattened, with links
// written out. Posts can be edited and deleted, and liked as the only
// reaction; DMs can be deleted for the bot only. X has no API for reading a
// post conversation back, so the adapter keeps recent posts in memory and the
// Chat records each thread's messages (Traits.PersistThreadHistory). Replies
// stream by being posted once complete.
package x

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/secret"
	"github.com/autonomousminds/chat-go/internal/tokenstore"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter. It needs ConsumerSecret and one of three
// ways to authenticate as the bot's account: a static AccessToken, a Token
// function, or ClientID and RefreshToken for managed refresh.
type Config struct {
	// ConsumerSecret is the app's API secret key, which answers X's CRC
	// checks and signs webhooks. Required.
	ConsumerSecret string

	// AccessToken is an OAuth 2.0 user-context access token. X's user
	// tokens expire after two hours, so a long-running bot needs Token or
	// managed refresh instead.
	AccessToken string

	// Token returns an access token for each API call, for apps that manage
	// tokens themselves.
	Token func(ctx context.Context) (string, error)

	// ClientID and RefreshToken turn on managed refresh: the adapter
	// renews the access token before it expires and saves the refresh token
	// X rotates on each renewal in the Chat's state store, so it survives
	// restarts and is shared by every instance. The refresh token needs the
	// offline.access scope.
	ClientID     string
	RefreshToken string

	// ClientSecret is the OAuth client's secret, for confidential clients.
	// When set, refreshes authenticate with it.
	ClientSecret string

	// EncryptionKey encrypts the tokens saved by managed refresh with
	// AES-256-GCM: 32 bytes, as 64 hex characters or base64. Empty saves
	// them in the clear.
	EncryptionKey string

	// UserID is the bot account's user ID. Empty means the ID of the
	// token's account, which Initialize asks X for.
	UserID string

	// UserName is the bot's handle, without "@", for mention detection.
	// Empty means the token account's handle.
	UserName string

	// APIURL is the X API host. Empty means https://api.x.com.
	APIURL string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with
	// a 30 second timeout.
	HTTPClient *http.Client

	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// DefaultAPIURL is the X API host.
const DefaultAPIURL = "https://api.x.com"

// PublicChannel is the channel of every post thread. PostChannelMessage
// posts to it as a new top-level post.
const PublicChannel = "x:public"

// Adapter is the X chat.Adapter. Create one with New.
type Adapter struct {
	cfg    Config
	apiURL string
	http   *http.Client
	emoji  *chat.EmojiResolver
	key    []byte // EncryptionKey, decoded

	mu       sync.RWMutex
	host     chat.Host
	botID    string
	userName string

	// tokens is the managed token, when Config turns on managed refresh.
	tokens *tokenstore.Store

	// sent holds the IDs of posts and DMs the adapter created, to tell the
	// webhook echoes of its own messages.
	sent *recent
	// replyTo maps a post thread to the post its next reply answers.
	replyTo *recent
	cache   *messageCache
}

var (
	_ chat.Adapter        = (*Adapter)(nil)
	_ chat.TraitsReporter = (*Adapter)(nil)
	_ chat.Streamer       = (*Adapter)(nil)
	_ chat.ChannelPoster  = (*Adapter)(nil)
	_ chat.MessageFetcher = (*Adapter)(nil)
	_ chat.UserFetcher    = (*Adapter)(nil)
	_ chat.DMOpener       = (*Adapter)(nil)
	_ chat.DMChecker      = (*Adapter)(nil)
)

// Bounds of the adapter's in-memory records.
const (
	sentLimit    = 1000
	replyToLimit = 1000
)

// New returns an X adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	apiURL := strings.TrimSuffix(cfg.APIURL, "/")
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	return &Adapter{
		cfg:      cfg,
		apiURL:   apiURL,
		http:     httpClient,
		emoji:    emoji,
		botID:    cfg.UserID,
		userName: cfg.UserName,
		sent:     newRecent(sentLimit),
		replyTo:  newRecent(replyToLimit),
		cache:    newMessageCache(defaultCachePerThread, defaultCacheWeight),
	}
}

// Name returns "x".
func (a *Adapter) Name() string { return "x" }

// UserName returns the bot's handle.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID returns the bot account's user ID.
func (a *Adapter) BotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botID
}

// Traits reports that the Chat must record each thread's history, since X
// cannot return a post conversation.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{PersistThreadHistory: true}
}

// Initialize checks the configuration and connects the adapter to host.
// Unless Config names both the bot's ID and handle, it asks X for the token
// account's; the ID is required, since DM threads and self-detection depend
// on it.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	if a.cfg.ConsumerSecret == "" {
		return errors.New("x: Config.ConsumerSecret is required")
	}
	managed := a.cfg.ClientID != "" || a.cfg.RefreshToken != ""
	if managed && (a.cfg.ClientID == "" || a.cfg.RefreshToken == "") {
		return errors.New("x: managed refresh needs both Config.ClientID and Config.RefreshToken")
	}
	if a.cfg.AccessToken == "" && a.cfg.Token == nil && !managed {
		return errors.New("x: an access token is required: set Config.AccessToken, Config.Token, or Config.ClientID and Config.RefreshToken")
	}
	if a.cfg.EncryptionKey != "" {
		key, err := secret.DecodeKey(a.cfg.EncryptionKey)
		if err != nil {
			return fmt.Errorf("x: Config.EncryptionKey: %w", err)
		}
		a.key = key
	}
	if managed {
		a.tokens = a.newTokenStore()
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()

	if a.cfg.UserID != "" && a.cfg.UserName != "" {
		return nil
	}
	me, err := a.me(ctx)
	if err != nil {
		if a.cfg.UserID == "" {
			return fmt.Errorf("x: learning the bot's user ID (set Config.UserID, or grant the token the users.read scope): %w", err)
		}
		// The ID is known; only the handle is missing, and the Chat's
		// user name stands in for it.
		host.Logger().WarnContext(ctx, "x: could not fetch the bot's handle", "error", err)
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.botID == "" {
		a.botID = me.ID
	}
	if a.cfg.UserName == "" && me.Username != "" {
		a.userName = me.Username
	}
	return nil
}

// ChannelID returns PublicChannel for a post thread, and threadID itself
// for a DM thread: a DM conversation has no wider container on X.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	if t.Kind == KindPost {
		return PublicChannel, nil
	}
	return threadID, nil
}

// IsDM reports whether threadID is a direct-message thread.
func (a *Adapter) IsDM(threadID string) bool {
	t, err := DecodeThreadID(threadID)
	return err == nil && t.Kind == KindDM
}

// OpenDM returns the thread ID of the bot's direct messages with the user
// whose ID is userID.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	t := ThreadID{Kind: KindDM, ConversationID: userID}
	if err := t.validate(); err != nil {
		return "", err
	}
	return t.String(), nil
}

// FetchThread describes a thread. Its Metadata holds "kind" and
// "conversationId".
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	channelID, _ := a.ChannelID(threadID) // threadID is valid
	return &chat.ThreadInfo{
		ID:         threadID,
		ChannelID:  channelID,
		Visibility: visibility(t.Kind),
		IsDM:       t.Kind == KindDM,
		Metadata:   map[string]any{"kind": string(t.Kind), "conversationId": t.ConversationID},
	}, nil
}

// RenderMarkdown renders a Markdown tree as plain text for X: formatting is
// dropped, lists get "•" and numbers, tables are drawn in ASCII and links
// are written as "label (url)".
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return RenderMarkdown(root) }

// Kind is the kind of an X thread.
type Kind string

// Thread kinds.
const (
	KindPost Kind = "post"
	KindDM   Kind = "dm"
)

// ThreadID identifies an X thread: a post conversation, by the ID of the
// post that started it, or a DM conversation, by the other person's user
// ID.
type ThreadID struct {
	Kind           Kind
	ConversationID string
}

// String encodes t as "x:{kind}:{conversationID}".
func (t ThreadID) String() string { return "x:" + string(t.Kind) + ":" + t.ConversationID }

// DecodeThreadID parses a thread ID made by ThreadID.String. Its error
// wraps chat.ErrInvalidThreadID.
func DecodeThreadID(id string) (ThreadID, error) {
	rest, ok := strings.CutPrefix(id, "x:")
	if !ok {
		return ThreadID{}, fmt.Errorf("x: %q: %w", id, chat.ErrInvalidThreadID)
	}
	kind, conversation, _ := strings.Cut(rest, ":")
	t := ThreadID{Kind: Kind(kind), ConversationID: conversation}
	if err := t.validate(); err != nil {
		return ThreadID{}, fmt.Errorf("x: %q: %w", id, chat.ErrInvalidThreadID)
	}
	return t, nil
}

func (t ThreadID) validate() error {
	if t.Kind != KindPost && t.Kind != KindDM || t.ConversationID == "" {
		return fmt.Errorf("x: thread %s: %w", t, chat.ErrInvalidThreadID)
	}
	return nil
}

func visibility(k Kind) chat.ChannelVisibility {
	if k == KindDM {
		return chat.VisibilityPrivate
	}
	return chat.VisibilityExternal
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("x: adapter is not initialized")
	}
	return a.host, nil
}

func (a *Adapter) identity() (botID, userName string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botID, a.userName
}
