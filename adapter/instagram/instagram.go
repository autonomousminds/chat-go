// Package instagram connects a chat.Chat to Instagram Direct Messages
// through the Instagram API with Instagram Login.
//
// The Adapter receives the webhooks of an Instagram professional account as
// an http.Handler, checking the signature on each, and sends through the
// Graph API. Every conversation is between the account and one person, so
// a thread is that pair, "instagram:{accountID}:{userID}".
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{instagram.New(instagram.Config{
//			AccessToken: os.Getenv("INSTAGRAM_ACCESS_TOKEN"),
//			AccountID:   os.Getenv("INSTAGRAM_ACCOUNT_ID"),
//			AppSecret:   os.Getenv("INSTAGRAM_APP_SECRET"),
//			VerifyToken: os.Getenv("INSTAGRAM_VERIFY_TOKEN"),
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/webhooks/instagram", bot.Webhook("instagram"))
//
// Instagram shows plain text only, so Markdown is flattened and links are
// written as "label (url)". Cards become quick replies or templates when
// they fit. Instagram cannot edit or delete messages, add reactions or
// return message history; the Chat records each thread's messages instead
// (Traits.PersistThreadHistory), and replies stream by being sent once
// complete. Messages can be sent only within 24 hours of the person's last
// message, or by a human agent with PostHumanAgentMessage.
package instagram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/graph"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// AccessToken is the Instagram User access token, with the
	// instagram_business_manage_messages permission. Required.
	AccessToken string

	// AccountID is the Instagram professional account's ID. Required.
	AccountID string

	// AppSecret is the Meta app's secret, which signs webhooks. Required.
	AppSecret string

	// VerifyToken is the token entered in the app's webhook settings, which
	// Meta sends back when it subscribes the webhook. Required.
	VerifyToken string

	// UserName is the bot's name. Empty means the account's username,
	// which Initialize asks the Graph API for.
	UserName string

	// APIURL is the Graph API host. Empty means https://graph.instagram.com.
	APIURL string

	// APIVersion is the Graph API version. Empty means v26.0.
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
	DefaultAPIURL     = "https://graph.instagram.com"
	DefaultAPIVersion = "v26.0"
)

// MessageLimit is the most bytes of UTF-8 in a text message. Longer text is
// sent as several messages.
const MessageLimit = 1000

// Adapter is the Instagram chat.Adapter. Create one with New.
type Adapter struct {
	cfg   Config
	graph *graph.Client
	emoji *chat.EmojiResolver

	mu       sync.RWMutex
	host     chat.Host
	userName string

	profiles meta.Cache[Profile] // by user ID
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.TraitsReporter       = (*Adapter)(nil)
	_ chat.Streamer             = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns an Instagram adapter. Errors in cfg are reported by
// Initialize.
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
		graph:    &graph.Client{Adapter: "instagram", BaseURL: apiURL + "/" + version, Token: cfg.AccessToken, HTTP: httpClient},
		emoji:    emoji,
		userName: cfg.UserName,
	}
}

// Name returns "instagram".
func (a *Adapter) Name() string { return "instagram" }

// UserName returns the bot's name.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID returns the account's ID, which stands for the bot.
func (a *Adapter) BotUserID() string { return a.cfg.AccountID }

// Traits reports that an Instagram conversation is one channel, handled
// one message at a time, whose history the Chat must record.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{LockScope: chat.LockChannel, PersistThreadHistory: true}
}

// Initialize checks the configuration, learns the account's username when
// Config does not name the bot, and connects the adapter to host.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	for _, field := range []struct{ name, value string }{
		{"AccessToken", a.cfg.AccessToken},
		{"AccountID", a.cfg.AccountID},
		{"AppSecret", a.cfg.AppSecret},
		{"VerifyToken", a.cfg.VerifyToken},
	} {
		if field.value == "" {
			return fmt.Errorf("instagram: Config.%s is required", field.name)
		}
	}
	if !validID(a.cfg.AccountID) {
		return fmt.Errorf("instagram: Config.AccountID %q is not an ID", a.cfg.AccountID)
	}
	userName := a.cfg.UserName
	if userName == "" {
		account, err := a.fetchProfile(ctx, a.cfg.AccountID, "name,username")
		if err != nil {
			return fmt.Errorf("instagram: learning the account's username: %w", err)
		}
		userName = account.DisplayName()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	a.userName = userName
	return nil
}

// ChannelID returns threadID: an Instagram conversation is its own channel.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return "", err
	}
	return threadID, nil
}

// IsDM reports true: every Instagram conversation is direct.
func (a *Adapter) IsDM(string) bool { return true }

// RenderMarkdown renders Markdown as the plain text Instagram shows, with
// links written as "label (url)", lists with their numbers or a "•", and the
// cells of a table separated by tabs.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return plainText(root) }

// OpenDM returns the thread ID of the account's conversation with the
// person whose Instagram-scoped ID is userID.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	t := ThreadID{AccountID: a.cfg.AccountID, UserID: userID}
	if err := t.validate(); err != nil {
		return "", err
	}
	return t.String(), nil
}

// FetchThread describes the conversation, named after the person's
// username when the account may read their profile.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	p, err := a.Profile(ctx, t.UserID)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   threadID,
		ChannelName: p.DisplayName(),
		Visibility:  chat.VisibilityPrivate,
		IsDM:        true,
		Metadata:    map[string]any{"profile": p},
	}, nil
}

// FetchMessages returns an empty page: the adapter reads no message
// history from Instagram. The Chat reads the history it recorded instead.
func (a *Adapter) FetchMessages(_ context.Context, threadID string, _ chat.FetchOptions) (*chat.MessagePage, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return nil, err
	}
	return &chat.MessagePage{}, nil
}

// Profile is an Instagram user's public profile.
type Profile struct {
	ID                string `json:"id"`
	Name              string `json:"name,omitempty"`
	Username          string `json:"username,omitempty"`
	ProfilePictureURL string `json:"profile_picture_url,omitempty"`
}

// DisplayName returns the username, else the name, else the ID.
func (p *Profile) DisplayName() string {
	switch {
	case p.Username != "":
		return p.Username
	case p.Name != "":
		return p.Name
	}
	return p.ID
}

// Profile returns the profile of the person with the Instagram-scoped ID
// userID, cached for an hour. When the Graph API refuses
// it, for lack of permission or because the person cannot be found, the
// profile holds only the ID.
func (a *Adapter) Profile(ctx context.Context, userID string) (*Profile, error) {
	if p, ok := a.profiles.Get(userID); ok {
		return &p, nil
	}
	if !validID(userID) {
		return nil, fmt.Errorf("instagram: invalid user ID %q: %w", userID, chat.ErrInvalidThreadID)
	}
	p, err := a.fetchProfile(ctx, userID, "name,username,profile_pic")
	if unreadable(err) {
		return &Profile{ID: userID}, nil
	}
	if err != nil {
		return nil, err
	}
	a.profiles.Put(userID, *p)
	return p, nil
}

// fetchProfile reads the given fields of the account or person id.
//
// See https://developers.facebook.com/docs/instagram-platform/instagram-api-with-instagram-login/messaging-api/user-profile
func (a *Adapter) fetchProfile(ctx context.Context, id, fields string) (*Profile, error) {
	var res struct {
		Name       string `json:"name"`
		Username   string `json:"username"`
		ProfilePic string `json:"profile_pic"`
	}
	path := "/" + id + "?" + url.Values{"fields": {fields}}.Encode()
	if err := a.graph.Do(ctx, "get profile", http.MethodGet, path, nil, "", &res); err != nil {
		return nil, err
	}
	return &Profile{ID: id, Name: res.Name, Username: res.Username, ProfilePictureURL: res.ProfilePic}, nil
}

// ThreadID identifies an Instagram conversation: the professional account
// and the Instagram-scoped ID of the person it talks to.
type ThreadID struct {
	AccountID string
	UserID    string
}

// String encodes the thread ID as "instagram:{AccountID}:{UserID}".
func (t ThreadID) String() string { return "instagram:" + t.AccountID + ":" + t.UserID }

func (t ThreadID) validate() error {
	if !validID(t.AccountID) || !validID(t.UserID) {
		return fmt.Errorf("instagram: invalid thread %q/%q: %w", t.AccountID, t.UserID, chat.ErrInvalidThreadID)
	}
	return nil
}

// DecodeThreadID parses a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	rest, ok := strings.CutPrefix(id, "instagram:")
	account, user, ok2 := strings.Cut(rest, ":")
	t := ThreadID{AccountID: account, UserID: user}
	if !ok || !ok2 || t.validate() != nil {
		return ThreadID{}, fmt.Errorf("instagram: thread ID %q: %w", id, chat.ErrInvalidThreadID)
	}
	return t, nil
}

// plainText renders a Markdown tree as RenderMarkdown describes. Tables get
// tabs because Instagram's font has no fixed width to line up columns with.
func plainText(root *markdown.Root) string {
	r := plaintext.Renderer{Table: func(t *markdown.Table) string { return markdown.PlainTextWithLinks(t) }}
	return strings.TrimSpace(r.Render(root))
}

// validID reports whether id can stand in a thread ID and a Graph API
// path: not empty, and free of separators.
func validID(id string) bool {
	return id != "" && !strings.ContainsAny(id, ":/?#%&.")
}

// unreadable reports whether err means the profile may not be read or
// does not exist, rather than that the request failed.
func unreadable(err error) bool {
	gerr, ok := errors.AsType[*graph.Error](err)
	return ok && !gerr.RateLimited() && (gerr.PermissionDenied() || gerr.StatusCode == http.StatusNotFound || gerr.Code == 100)
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("instagram: adapter is not initialized")
	}
	return a.host, nil
}
