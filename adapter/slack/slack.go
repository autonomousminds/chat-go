// Package slack connects a chat.Chat to Slack.
//
// The Adapter receives Slack's Events API, interactivity and slash command
// requests as an http.Handler, and posts through the Web API. It works for an
// app in one workspace, with a bot token, or for an app installed in many,
// with the token of each workspace found per request (see Installations).
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{slack.New(slack.Config{
//			BotToken:      os.Getenv("SLACK_BOT_TOKEN"),
//			SigningSecret: os.Getenv("SLACK_SIGNING_SECRET"),
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/slack/events", bot.Webhook("slack"))
package slack

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/internal/secret"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// BotToken is the bot token (xoxb-…) of an app in a single workspace.
	// Leave it empty for an app installed in many workspaces: each request
	// then uses the token Installations finds for its workspace.
	BotToken string

	// SigningSecret verifies that requests come from Slack. Required unless
	// VerifyRequest is set.
	SigningSecret string

	// VerifyRequest, if set, replaces signature verification, for apps behind
	// a proxy that verifies requests itself. It gets the request and its body
	// and returns an error to reject it.
	VerifyRequest func(r *http.Request, body []byte) error

	// Installations finds a workspace's installation when BotToken is empty.
	// Nil means the Chat's state store, written by SetInstallation and
	// HandleOAuthCallback.
	Installations InstallationStore

	// EncryptionKey, if set, encrypts bot tokens in the state store: 32 bytes
	// as 64 hex or 44 base64 characters.
	EncryptionKey string

	// InstallationKeyPrefix starts the state keys of installations. Empty
	// means "slack:installation".
	InstallationKeyPrefix string

	// ClientID and ClientSecret are the app's OAuth credentials, needed by
	// HandleOAuthCallback.
	ClientID, ClientSecret string

	// BotUserID is the bot's user ID. Empty means the adapter asks Slack at
	// Initialize, when BotToken is set.
	BotUserID string

	// UserName is the bot's name. Empty means the name Slack gives at
	// Initialize, or else the Chat's UserName.
	UserName string

	// APIURL is the Web API's base URL. Empty means DefaultAPIURL.
	APIURL string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with a
	// 30 second timeout, and ten minutes for uploading or downloading a file.
	HTTPClient *http.Client

	// Emoji translates reactions and :shortcodes:. Nil means the well-known
	// emoji.
	Emoji *chat.EmojiResolver

	// DisableNativeStreaming makes Stream leave streaming to the Chat, which
	// posts a message and edits it, instead of using Slack's streaming API.
	DisableNativeStreaming bool

	// StreamSegmentMaxAge is how long one message of a natively streamed
	// reply is appended to before the reply continues in a new message.
	// Slack ends a stream ten minutes after it starts. Zero means
	// DefaultStreamSegmentMaxAge.
	StreamSegmentMaxAge time.Duration

	// AgentView turns on Slack's agent experience, the agent_view manifest
	// mode. Each top-level direct message starts its own conversation, an
	// agent session whose state Slack shows: processing while the bot
	// works, active when it waits for the user. The user can stop a reply,
	// which cancels the handler's context (see AgentSessionStoppedEvent),
	// and rename the session.
	AgentView bool

	// SessionTitle titles a new agent session from its first message.
	// Nil means the message's first line, cut at 80 characters.
	SessionTitle func(ctx context.Context, m *chat.Message) (string, error)

	// NoSessionTitle leaves new agent sessions untitled.
	NoSessionTitle bool
}

// Adapter is the Slack chat.Adapter. Create one with New.
type Adapter struct {
	cfg    Config
	client *Client
	emoji  *chat.EmojiResolver
	key    []byte // decoded EncryptionKey
	keyErr error

	mu        sync.RWMutex
	host      chat.Host
	botUserID string
	botID     string
	userName  string

	// noNativeStreaming holds the cacheScope of every workspace that rejected
	// Slack's streaming API as unavailable, so later streams there skip
	// straight to the Chat's post-and-edit fallback.
	noNativeStreaming sync.Map

	// now is the clock for signature checks and stream segments; tests
	// replace it.
	now func() time.Time
	// sleep waits before a streaming call is repeated; tests replace it.
	sleep func(ctx context.Context, d time.Duration) error
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.Streamer             = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.EphemeralPoster      = (*Adapter)(nil)
	_ chat.Scheduler            = (*Adapter)(nil)
	_ chat.ModalOpener          = (*Adapter)(nil)
	_ chat.UserFetcher          = (*Adapter)(nil)
	_ chat.MessageFetcher       = (*Adapter)(nil)
	_ chat.ChannelPoster        = (*Adapter)(nil)
	_ chat.ChannelFetcher       = (*Adapter)(nil)
	_ chat.ThreadLister         = (*Adapter)(nil)
	_ chat.Mentioner            = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
	_ chat.LinkRehydrater       = (*Adapter)(nil)
)

// New returns a Slack adapter.
func New(cfg Config) *Adapter {
	httpClient, fileClient := cfg.HTTPClient, cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
		fileClient = &http.Client{Timeout: 10 * time.Minute}
	}
	apiURL := cfg.APIURL
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	if !strings.HasSuffix(apiURL, "/") {
		apiURL += "/"
	}
	a := &Adapter{
		cfg:       cfg,
		emoji:     cfg.Emoji,
		botUserID: cfg.BotUserID,
		userName:  cfg.UserName,
		now:       time.Now,
		sleep:     pause.For,
	}
	if a.emoji == nil {
		a.emoji = chat.NewEmojiResolver(nil)
	}
	if cfg.EncryptionKey != "" {
		a.key, a.keyErr = secret.DecodeKey(cfg.EncryptionKey)
	}
	a.client = &Client{
		httpClient: httpClient,
		fileClient: fileClient,
		apiURL:     apiURL,
		token:      a.defaultToken,
		shareWaits: []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second},
	}
	return a
}

// Name implements chat.Adapter. It is "slack".
func (a *Adapter) Name() string { return "slack" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID implements chat.Adapter. In a workspace other than the one
// BotToken belongs to, the bot's ID comes from the request's installation.
func (a *Adapter) BotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botUserID
}

// Client returns the adapter's Web API client, for calls the adapter does
// not wrap. Inside a handler, pass the handler's context so the call uses the
// right workspace's token.
func (a *Adapter) Client() *Client { return a.client }

// Initialize implements chat.Adapter. With a BotToken and no BotUserID, it
// asks Slack who the bot is.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	if a.keyErr != nil {
		return fmt.Errorf("slack: EncryptionKey: %w", a.keyErr)
	}
	if a.cfg.SigningSecret == "" && a.cfg.VerifyRequest == nil {
		return fmt.Errorf("slack: SigningSecret or VerifyRequest is required")
	}
	a.mu.Lock()
	a.host = host
	needIdentity := a.cfg.BotToken != "" && a.botUserID == ""
	a.mu.Unlock()
	if !needIdentity {
		return nil
	}
	var auth struct {
		Response
		UserID string `json:"user_id"`
		BotID  string `json:"bot_id"`
		User   string `json:"user"`
	}
	if err := a.client.Call(ctx, "auth.test", nil, &auth); err != nil {
		return fmt.Errorf("slack: identifying the bot: %w", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botUserID, a.botID = auth.UserID, auth.BotID
	if a.cfg.UserName == "" && auth.User != "" {
		a.userName = auth.User
	}
	return nil
}

// ChannelID implements chat.Adapter.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	return "slack:" + t.Channel, nil
}

// IsDM implements chat.DMChecker. Slack DM channel IDs start with D.
func (a *Adapter) IsDM(threadID string) bool {
	t, err := DecodeThreadID(threadID)
	return err == nil && strings.HasPrefix(t.Channel, "D")
}

// MentionUser implements chat.Mentioner.
func (a *Adapter) MentionUser(userID string) string { return "<@" + userID + ">" }

// RenderMarkdown implements chat.Adapter. Slack renders Markdown itself, so
// this is standard Markdown.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return markdown.String(root) }

// ThreadID identifies a Slack thread: a channel and the timestamp of the
// thread's first message. A top-level DM conversation has no timestamp.
type ThreadID struct {
	Channel  string
	ThreadTS string
}

// String encodes t as a chat thread ID, "slack:{channel}:{ts}".
func (t ThreadID) String() string { return "slack:" + t.Channel + ":" + t.ThreadTS }

// DecodeThreadID decodes a chat thread ID made by ThreadID.String.
func DecodeThreadID(threadID string) (ThreadID, error) {
	parts := strings.Split(threadID, ":")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "slack" || parts[1] == "" {
		return ThreadID{}, fmt.Errorf("slack: %q: %w", threadID, chat.ErrInvalidThreadID)
	}
	t := ThreadID{Channel: parts[1]}
	if len(parts) == 3 {
		t.ThreadTS = parts[2]
	}
	return t, nil
}

// defaultToken is the token of calls whose context carries none.
func (a *Adapter) defaultToken(context.Context) (string, error) {
	if a.cfg.BotToken == "" {
		return "", ErrNoToken
	}
	return a.cfg.BotToken, nil
}

// hostOf returns the Chat the adapter was initialized with.
func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, fmt.Errorf("slack: adapter used before Initialize")
	}
	return a.host, nil
}

// botIdentity returns the bot's user and bot IDs for the request's
// workspace.
func (a *Adapter) botIdentity(ctx context.Context) (userID, botID string) {
	if w, ok := workspaceFrom(ctx); ok && w.botUserID != "" {
		return w.botUserID, ""
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botUserID, a.botID
}
