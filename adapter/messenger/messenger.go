// Package messenger connects a chat.Chat to Facebook Messenger through
// Meta's Messenger Platform.
//
// The Adapter receives the webhooks of a Facebook Page as an http.Handler,
// checking the signature on each, and sends through the Graph API. Every
// Messenger conversation is between the Page and one person, so a thread
// is that person, "messenger:{PSID}".
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{messenger.New(messenger.Config{
//			PageAccessToken: os.Getenv("FACEBOOK_PAGE_ACCESS_TOKEN"),
//			AppSecret:       os.Getenv("FACEBOOK_APP_SECRET"),
//			VerifyToken:     os.Getenv("FACEBOOK_VERIFY_TOKEN"),
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/webhooks/messenger", bot.Webhook("messenger"))
//
// Messenger cannot edit or delete messages, add reactions or return message
// history. The Chat records each thread's messages instead
// (Traits.PersistThreadHistory), and replies stream by being sent once
// complete. Cards become button or generic templates when they fit.
package messenger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
	// PageAccessToken is the Page's access token, with the
	// pages_messaging permission. Required.
	PageAccessToken string

	// AppSecret is the Meta app's secret, which signs webhooks. Required.
	AppSecret string

	// VerifyToken is the token entered in the app's webhook settings, which
	// Meta sends back when it subscribes the webhook. Required.
	VerifyToken string

	// PageID is the Page's ID. Empty means Initialize asks the Graph API.
	PageID string

	// UserName is the bot's name. Empty means the Page's name.
	UserName string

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

// MessageLimit is the most characters, in UTF-16 code units, of a text
// message. Longer text is sent as several messages.
const MessageLimit = 2000

// Adapter is the Messenger chat.Adapter. Create one with New.
type Adapter struct {
	cfg   Config
	graph *graph.Client
	emoji *chat.EmojiResolver

	mu       sync.RWMutex
	host     chat.Host
	pageID   string
	userName string

	profiles meta.Cache[Profile] // by PSID
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.TraitsReporter       = (*Adapter)(nil)
	_ chat.Streamer             = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.ReadMarker           = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns a Messenger adapter. Errors in cfg are reported by Initialize.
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
		graph:    &graph.Client{Adapter: "messenger", BaseURL: apiURL + "/" + version, Token: cfg.PageAccessToken, HTTP: httpClient},
		emoji:    emoji,
		pageID:   cfg.PageID,
		userName: cfg.UserName,
	}
}

// Name returns "messenger".
func (a *Adapter) Name() string { return "messenger" }

// UserName returns the bot's name.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID returns the Page's ID, which stands for the bot.
func (a *Adapter) BotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.pageID
}

// Traits reports that a Messenger conversation is one channel, handled one
// message at a time, whose history the Chat must record.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{LockScope: chat.LockChannel, PersistThreadHistory: true}
}

// Initialize checks the configuration, learns the Page's ID and name when
// Config does not give them, and connects the adapter to host.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	for _, field := range []struct{ name, value string }{
		{"PageAccessToken", a.cfg.PageAccessToken},
		{"AppSecret", a.cfg.AppSecret},
		{"VerifyToken", a.cfg.VerifyToken},
	} {
		if field.value == "" {
			return fmt.Errorf("messenger: Config.%s is required", field.name)
		}
	}
	var page struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if a.cfg.PageID == "" || a.cfg.UserName == "" {
		if err := a.graph.Do(ctx, "get page", http.MethodGet, "/me?fields=id,name", nil, "", &page); err != nil {
			return fmt.Errorf("messenger: learning the Page's identity: %w", err)
		}
		if a.cfg.PageID == "" && page.ID == "" {
			return errors.New("messenger: learning the Page's identity: the API returned no ID")
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	if a.pageID == "" {
		a.pageID = page.ID
	}
	if a.userName == "" {
		a.userName = page.Name
	}
	if a.userName == "" {
		a.userName = "messenger-bot"
	}
	return nil
}

// ChannelID returns threadID: a Messenger conversation is its own channel.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return "", err
	}
	return threadID, nil
}

// IsDM reports true: every Messenger conversation is direct.
func (a *Adapter) IsDM(string) bool { return true }

// RenderMarkdown renders Markdown as Markdown text, without escapes and with
// tables as monospace blocks: Messenger shows text as it is sent.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return plaintext.Markdown(root) }

// OpenDM returns the thread ID of the conversation with the person whose
// Page-scoped ID is userID. Messenger delivers messages only within 24
// hours of the person's last message, outside of message tags.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	t := ThreadID{PSID: userID}
	if err := t.validate(); err != nil {
		return "", err
	}
	return t.String(), nil
}

// FetchThread describes the conversation, named after the person's
// profile when the Page may read it.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	p, err := a.Profile(ctx, t.PSID)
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

// FetchMessages returns an empty page: the Messenger Platform has no
// message history. The Chat reads the history it recorded instead.
func (a *Adapter) FetchMessages(_ context.Context, threadID string, _ chat.FetchOptions) (*chat.MessagePage, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return nil, err
	}
	return &chat.MessagePage{}, nil
}

// Profile is a person's public profile, as the Page sees it.
type Profile struct {
	ID         string `json:"id"`
	FirstName  string `json:"first_name,omitempty"`
	LastName   string `json:"last_name,omitempty"`
	ProfilePic string `json:"profile_pic,omitempty"`
}

// DisplayName returns the person's name, or their ID when the profile has
// none.
func (p *Profile) DisplayName() string {
	if name := strings.TrimSpace(p.FirstName + " " + p.LastName); name != "" {
		return name
	}
	return p.ID
}

// Profile returns the profile of the person with the Page-scoped ID psid,
// cached for an hour. When the Graph API refuses it, for
// lack of permission or because the person cannot be found, the profile
// holds only the ID.
func (a *Adapter) Profile(ctx context.Context, psid string) (*Profile, error) {
	if p, ok := a.profiles.Get(psid); ok {
		return &p, nil
	}
	if err := (ThreadID{PSID: psid}).validate(); err != nil {
		return nil, err
	}
	p := &Profile{}
	err := a.graph.Do(ctx, "get profile", http.MethodGet, "/"+psid+"?fields=first_name,last_name,profile_pic", nil, "", p)
	if unreadable(err) {
		return &Profile{ID: psid}, nil
	}
	if err != nil {
		return nil, err
	}
	p.ID = psid
	a.profiles.Put(psid, *p)
	return p, nil
}

// ThreadID identifies a Messenger conversation: the Page-scoped ID of the
// person the Page talks to.
type ThreadID struct {
	PSID string
}

// String encodes the thread ID as "messenger:{PSID}".
func (t ThreadID) String() string { return "messenger:" + t.PSID }

func (t ThreadID) validate() error {
	if t.PSID == "" || strings.ContainsAny(t.PSID, ":/?#") {
		return fmt.Errorf("messenger: invalid user ID %q: %w", t.PSID, chat.ErrInvalidThreadID)
	}
	return nil
}

// DecodeThreadID parses a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	psid, ok := strings.CutPrefix(id, "messenger:")
	t := ThreadID{PSID: psid}
	if !ok || t.validate() != nil {
		return ThreadID{}, fmt.Errorf("messenger: thread ID %q: %w", id, chat.ErrInvalidThreadID)
	}
	return t, nil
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
		return nil, errors.New("messenger: adapter is not initialized")
	}
	return a.host, nil
}
