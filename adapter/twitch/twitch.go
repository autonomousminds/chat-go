// Package twitch connects a chat.Chat to Twitch chat rooms and whispers.
//
// The Adapter receives EventSub webhooks as an http.Handler, checking the
// signature and age of each, and calls the Helix API: chat messages go out
// as the bot account with an app access token the adapter mints itself,
// and whispers with the bot's user access token.
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{twitch.New(twitch.Config{
//			ClientID:      os.Getenv("TWITCH_CLIENT_ID"),
//			ClientSecret:  os.Getenv("TWITCH_CLIENT_SECRET"),
//			WebhookSecret: os.Getenv("TWITCH_WEBHOOK_SECRET"),
//			UserName:      "mybot",
//			RefreshToken:  os.Getenv("TWITCH_REFRESH_TOKEN"), // for whispers
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/webhooks/twitch", bot.Webhook("twitch"))
//
// Then subscribe once to each chat room, and to whispers, with
// SubscribeToChat and SubscribeToWhispers.
//
// A broadcaster's chat room is one thread, "twitch:{broadcasterID}", handled
// one message at a time; whispers with a person are "twitch:whisper:{userID}".
// An @mention of the bot, or a reply to one of its messages, is a mention.
// Messages are one line of plain text, cut at 500 characters. Twitch cannot
// edit messages, react, show typing or send files, and has no history: the
// Chat records each thread's messages (Traits.PersistThreadHistory).
package twitch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// Config configures an Adapter.
type Config struct {
	// ClientID and ClientSecret are the Twitch application's. The adapter
	// mints app access tokens with them, and refreshes the user token.
	// Required.
	ClientID     string
	ClientSecret string

	// WebhookSecret signs EventSub notifications: 10 to 100 characters, the
	// same as the subscriptions are created with. Required.
	WebhookSecret string

	// UserID and UserName are the bot account's ID and login. One is
	// required; Initialize looks the other up.
	UserID   string
	UserName string

	// The bot's user access token, for whispers only, with the
	// user:manage:whispers scope. Set at most one way:
	//
	//   - UserAccessToken alone, a static token;
	//   - RefreshToken, with UserAccessToken optional, for managed refresh:
	//     the adapter renews the token and saves it, and the refresh token
	//     Twitch may rotate, in the Chat's state store, shared by every
	//     instance;
	//   - UserToken, a function for apps that manage tokens themselves.
	UserAccessToken string
	RefreshToken    string
	UserToken       func(ctx context.Context) (string, error)

	// EncryptionKey encrypts the tokens saved in the state store with
	// AES-256-GCM: 32 bytes, as 64 hex characters or base64. Empty saves
	// them in the clear.
	EncryptionKey string

	// APIURL is the Helix API. Empty means https://api.twitch.tv/helix.
	APIURL string
	// AuthURL is the OAuth service. Empty means https://id.twitch.tv/oauth2.
	AuthURL string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with
	// a 30 second timeout.
	HTTPClient *http.Client

	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// Defaults of Config.
const (
	DefaultAPIURL  = "https://api.twitch.tv/helix"
	DefaultAuthURL = "https://id.twitch.tv/oauth2"
)

// Message limits, in characters.
const (
	// ChatMessageLimit is the longest chat message.
	ChatMessageLimit = 500
	// WhisperLimit is the longest whisper to a person who has whispered the
	// bot.
	WhisperLimit = 10000
	// FirstWhisperLimit is the longest whisper to anyone else: Twitch cuts
	// longer ones silently.
	FirstWhisperLimit = 500
)

// Adapter is the Twitch chat.Adapter. Create one with New.
type Adapter struct {
	cfg     Config
	apiURL  string
	authURL string
	http    *http.Client
	emoji   *chat.EmojiResolver
	key     []byte // EncryptionKey, decoded

	mu       sync.RWMutex
	host     chat.Host
	botID    string
	userName string

	// appTokens and userTokens are the managed tokens; userTokens is nil
	// without managed refresh.
	appTokens  *tokenstore.Store
	userTokens *tokenstore.Store
}

var (
	_ chat.Adapter        = (*Adapter)(nil)
	_ chat.TraitsReporter = (*Adapter)(nil)
	_ chat.Streamer       = (*Adapter)(nil)
	_ chat.Replier        = (*Adapter)(nil)
	_ chat.ChannelPoster  = (*Adapter)(nil)
	_ chat.UserFetcher    = (*Adapter)(nil)
	_ chat.DMOpener       = (*Adapter)(nil)
	_ chat.DMChecker      = (*Adapter)(nil)
)

// New returns a Twitch adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	return &Adapter{
		cfg:      cfg,
		apiURL:   strings.TrimSuffix(firstNonEmpty(cfg.APIURL, DefaultAPIURL), "/"),
		authURL:  strings.TrimSuffix(firstNonEmpty(cfg.AuthURL, DefaultAuthURL), "/"),
		http:     httpClient,
		emoji:    emoji,
		botID:    cfg.UserID,
		userName: strings.ToLower(cfg.UserName),
	}
}

// Name returns "twitch".
func (a *Adapter) Name() string { return "twitch" }

// UserName returns the bot's login.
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

// Traits reports that a chat room is handled one message at a time, and
// that the Chat must record each thread's history, since Twitch has none.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{LockScope: chat.LockChannel, PersistThreadHistory: true}
}

// Initialize checks the configuration, looks up the bot's ID or login when
// Config names only one, and connects the adapter to host.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	switch {
	case a.cfg.ClientID == "" || a.cfg.ClientSecret == "":
		return errors.New("twitch: Config.ClientID and Config.ClientSecret are required")
	case len(a.cfg.WebhookSecret) < 10 || len(a.cfg.WebhookSecret) > 100:
		return errors.New("twitch: Config.WebhookSecret must be 10 to 100 characters long")
	case a.cfg.UserID == "" && a.cfg.UserName == "":
		return errors.New("twitch: Config.UserID or Config.UserName is required")
	case a.cfg.UserToken != nil && (a.cfg.UserAccessToken != "" || a.cfg.RefreshToken != ""):
		return errors.New("twitch: Config.UserToken excludes Config.UserAccessToken and Config.RefreshToken")
	}
	if a.cfg.EncryptionKey != "" {
		key, err := secret.DecodeKey(a.cfg.EncryptionKey)
		if err != nil {
			return fmt.Errorf("twitch: Config.EncryptionKey: %w", err)
		}
		a.key = key
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	a.appTokens = a.newAppTokenStore()

	if a.cfg.UserID == "" || a.cfg.UserName == "" {
		if err := a.learnIdentity(ctx); err != nil {
			if a.cfg.UserID == "" {
				return err
			}
			// The ID is known; only the login is missing, and the Chat's
			// user name stands in for it.
			host.Logger().WarnContext(ctx, "twitch: could not look up the bot's login", "error", err)
		}
	}
	if a.cfg.RefreshToken != "" {
		a.userTokens = a.newUserTokenStore()
	}
	return nil
}

// learnIdentity looks the bot up by the ID or login Config names.
func (a *Adapter) learnIdentity(ctx context.Context) error {
	query := map[string]string{"login": strings.ToLower(a.cfg.UserName)}
	if a.cfg.UserID != "" {
		query = map[string]string{"id": a.cfg.UserID}
	}
	users, err := helix[User](ctx, a, appToken, http.MethodGet, "/users", query, nil)
	if err != nil {
		return fmt.Errorf("twitch: looking up the bot account: %w", err)
	}
	if len(users.Data) == 0 {
		return fmt.Errorf("twitch: no Twitch account %v: set Config.UserID, or Config.UserName to the bot's login", query)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botID = users.Data[0].ID
	if a.cfg.UserName == "" {
		a.userName = users.Data[0].Login
	}
	return nil
}

// ChannelID returns threadID: a chat room is both a channel and its only
// thread, and a whisper conversation is its own channel.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return "", err
	}
	return threadID, nil
}

// IsDM reports whether threadID is a whisper conversation.
func (a *Adapter) IsDM(threadID string) bool {
	t, err := DecodeThreadID(threadID)
	return err == nil && t.Whisper
}

// OpenDM returns the thread ID of whispers with the user whose ID is
// userID.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	t := ThreadID{Whisper: true, UserID: userID}
	if err := t.validate(); err != nil {
		return "", err
	}
	return t.String(), nil
}

// FetchThread describes a thread. Its Metadata holds "broadcasterUserId"
// for a chat room and "userId" for whispers.
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	info := &chat.ThreadInfo{ID: threadID, ChannelID: threadID, IsDM: t.Whisper}
	if t.Whisper {
		info.Visibility = chat.VisibilityPrivate
		info.Metadata = map[string]any{"kind": "whisper", "userId": t.UserID}
	} else {
		info.Visibility = chat.VisibilityExternal
		info.Metadata = map[string]any{"kind": "chat", "broadcasterUserId": t.BroadcasterID}
	}
	return info, nil
}

// FetchMessages returns no messages: Twitch has no history API, and the
// Chat reads the history it records instead.
func (a *Adapter) FetchMessages(_ context.Context, threadID string, _ chat.FetchOptions) (*chat.MessagePage, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return nil, err
	}
	return &chat.MessagePage{}, nil
}

// RenderMarkdown renders a Markdown tree as one line of plain text.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return RenderMarkdown(root) }

// ThreadID identifies a Twitch thread: a broadcaster's chat room, or
// whispers with a user.
type ThreadID struct {
	// BroadcasterID is the chat room's broadcaster, when Whisper is false.
	BroadcasterID string
	// Whisper marks a whisper conversation with the user UserID.
	Whisper bool
	UserID  string
}

// String encodes t as "twitch:{broadcasterID}" or "twitch:whisper:{userID}".
func (t ThreadID) String() string {
	if t.Whisper {
		return "twitch:whisper:" + t.UserID
	}
	return "twitch:" + t.BroadcasterID
}

// DecodeThreadID parses a thread ID made by ThreadID.String. Its error
// wraps chat.ErrInvalidThreadID.
func DecodeThreadID(id string) (ThreadID, error) {
	parts := strings.Split(id, ":")
	var t ThreadID
	switch {
	case len(parts) == 2 && parts[0] == "twitch" && parts[1] != "whisper":
		t = ThreadID{BroadcasterID: parts[1]}
	case len(parts) == 3 && parts[0] == "twitch" && parts[1] == "whisper":
		t = ThreadID{Whisper: true, UserID: parts[2]}
	default:
		return ThreadID{}, fmt.Errorf("twitch: %q: %w", id, chat.ErrInvalidThreadID)
	}
	if err := t.validate(); err != nil {
		return ThreadID{}, err
	}
	return t, nil
}

func (t ThreadID) validate() error {
	id := t.BroadcasterID
	if t.Whisper {
		id = t.UserID
	}
	if id == "" || strings.Contains(id, ":") {
		return fmt.Errorf("twitch: thread %s: %w", t, chat.ErrInvalidThreadID)
	}
	return nil
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("twitch: adapter is not initialized")
	}
	return a.host, nil
}

func (a *Adapter) identity() (botID, userName string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botID, a.userName
}

func (a *Adapter) isBot(userID string) bool {
	botID, _ := a.identity()
	return botID != "" && userID == botID
}

// state returns the Chat's state store, for the token stores.
func (a *Adapter) state() (chat.StateStore, error) {
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	return host.State(), nil
}

// background runs a task that the Chat waits for when it shuts down.
func (a *Adapter) background(ctx context.Context, task func(context.Context) error) {
	if host, err := a.hostOf(); err == nil {
		host.Go(ctx, task)
	}
}

func (a *Adapter) newAppTokenStore() *tokenstore.Store {
	return &tokenstore.Store{
		Key:   "twitch:app-token:" + a.cfg.ClientID,
		State: a.state,
		Go:    a.background,
		Refresh: func(ctx context.Context, _ tokenstore.Token) (tokenstore.Token, error) {
			return a.requestToken(ctx, "app access token", map[string]string{"grant_type": "client_credentials"}, time.Hour)
		},
		EncryptionKey: a.key,
		Expire:        true,
	}
}

// newUserTokenStore returns the store of the managed user token. It is
// keyed by the bot account, so two bots of one app keep their own, and
// seeded by the configured refresh token, so a token minted from an older
// one is ignored after the bot is authorized again.
func (a *Adapter) newUserTokenStore() *tokenstore.Store {
	botID, _ := a.identity()
	seed := sha256.Sum256([]byte(a.cfg.RefreshToken))
	initial := tokenstore.Token{RefreshToken: a.cfg.RefreshToken}
	if a.cfg.UserAccessToken != "" {
		// A configured token has no known expiry: it is used until Twitch
		// refuses it.
		initial.AccessToken = a.cfg.UserAccessToken
		initial.ExpiresAt = time.Now().AddDate(100, 0, 0)
	}
	return &tokenstore.Store{
		Key:   "twitch:oauth:" + a.cfg.ClientID + ":" + botID,
		State: a.state,
		Go:    a.background,
		Refresh: func(ctx context.Context, current tokenstore.Token) (tokenstore.Token, error) {
			return a.requestToken(ctx, "user access token", map[string]string{
				"grant_type":    "refresh_token",
				"refresh_token": current.RefreshToken,
			}, 4*time.Hour)
		},
		Initial:       initial,
		Seed:          hex.EncodeToString(seed[:]),
		EncryptionKey: a.key,
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
