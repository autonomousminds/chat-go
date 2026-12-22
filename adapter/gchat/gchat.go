// Package gchat connects a chat.Chat to Google Chat.
//
// The Adapter is an http.Handler for the requests Google Chat sends an HTTP
// endpoint app (messages that mention the app, direct messages, card
// clicks, the app being added to a space) and for Pub/Sub pushes of
// Workspace Events, which carry every message and reaction in the spaces
// the app subscribes to. Each request's bearer token is verified. Replies
// go through the Google Chat REST API as the app's service account.
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{gchat.New(gchat.Config{
//			Credentials:   serviceAccountJSON,
//			BotUserID:     "users/123456789",
//			EndpointURL:   "https://bot.example.com/webhooks/gchat",
//			ProjectNumber: "123456789012",
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/webhooks/gchat", bot.Webhook("gchat"))
//
// A thread is a Google Chat thread in a space; every message of a direct
// message space belongs to one conversation. Google Chat has no typing
// indicator for apps.
package gchat

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// Credentials is a service account key file, the JSON with client_email
	// and private_key, that the app calls the API as. Either Credentials or
	// Token is required.
	Credentials []byte

	// Token, if set, supplies OAuth access tokens in place of Credentials,
	// for Application Default Credentials or workload identity: wrap
	// golang.org/x/oauth2/google there. subject is the user to impersonate
	// with domain-wide delegation, or "".
	Token func(ctx context.Context, scopes []string, subject string) (string, error)

	// BotUserID is the app's user resource name, "users/{id}": the
	// sender.name of a message the app sent. It tells the app's own messages
	// and mentions from other apps'. Without it every app's message counts
	// as the bot's own, so that the bot never answers itself.
	BotUserID string

	// ProjectNumber is the Google Cloud project number, the audience of
	// webhook tokens when the app's authentication audience is "Project
	// number".
	ProjectNumber string

	// EndpointURL is the app's HTTP endpoint URL. It is the audience of
	// webhook tokens when the app's authentication audience is "HTTP
	// endpoint URL", as for every Workspace add-on, and the function that
	// card buttons call. Empty means card buttons call the URL of the last
	// verified request.
	EndpointURL string

	// WorkspaceAddOnServiceAccountEmail is the app's own add-on service
	// account, service-{projectNumber}@gcp-sa-gsuiteaddons.iam.gserviceaccount.com,
	// which signs the webhooks of Workspace add-on Chat apps. Without it,
	// add-on tokens are refused, since any add-on project can mint one for
	// a public endpoint.
	WorkspaceAddOnServiceAccountEmail string

	// PubSubAudience is the audience of Pub/Sub push tokens, usually the
	// push endpoint URL.
	PubSubAudience string

	// PubSubServiceAccountEmail is the service account the Pub/Sub push
	// subscription authenticates as. Pushes from any other are refused.
	PubSubServiceAccountEmail string

	// DisableSignatureVerification accepts requests without verifying their
	// tokens, for development. Without it, Initialize fails unless one of
	// ProjectNumber, EndpointURL and PubSubAudience is set, and requests of
	// a kind no verifier covers are refused.
	DisableSignatureVerification bool

	// PubSubTopic, "projects/{project}/topics/{topic}", receives the
	// Workspace Events of each space the app is added to or subscribes a
	// thread in, so that the app sees every message there, not only
	// mentions.
	PubSubTopic string

	// ImpersonateUser is a user the service account acts for with
	// domain-wide delegation: to create Workspace Events subscriptions, to
	// read message history and to open new direct messages.
	ImpersonateUser string

	// UserName is the bot's name; mentions of the bot are rewritten to
	// "@" + UserName. Empty means "bot".
	UserName string

	// APIURL replaces https://chat.googleapis.com and WorkspaceEventsURL
	// replaces https://workspaceevents.googleapis.com, for tests and
	// proxies.
	APIURL             string
	WorkspaceEventsURL string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with
	// a 30 second timeout.
	HTTPClient *http.Client

	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// Adapter is the Google Chat chat.Adapter. Create one with New.
type Adapter struct {
	cfg    Config
	api    string
	events string
	http   *http.Client
	emoji  *chat.EmojiResolver
	tokens *tokenSource

	// Keys of the two kinds of webhook token: Google's OpenID keys sign
	// endpoint-URL and Pub/Sub tokens, the Chat service account's own keys
	// sign project-number tokens.
	oidcKeys *jwt.KeySet
	chatKeys *jwt.KeySet

	users  *userCache
	subs   subscriptionGroup
	spaces spaceKinds

	mu       sync.RWMutex
	host     chat.Host
	endpoint string // learnt from verified requests when EndpointURL is empty

	now func() time.Time
	// sleep waits between looks at an operation. Tests replace it.
	sleep func(ctx context.Context, d time.Duration) error
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.ChannelPoster        = (*Adapter)(nil)
	_ chat.ChannelFetcher       = (*Adapter)(nil)
	_ chat.ThreadLister         = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.EphemeralPoster      = (*Adapter)(nil)
	_ chat.MessageFetcher       = (*Adapter)(nil)
	_ chat.UserFetcher          = (*Adapter)(nil)
	_ chat.SubscriptionObserver = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns a Google Chat adapter. Errors in cfg are reported by
// Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	a := &Adapter{
		cfg:    cfg,
		api:    strings.TrimRight(firstNonEmpty(cfg.APIURL, "https://chat.googleapis.com"), "/"),
		events: strings.TrimRight(firstNonEmpty(cfg.WorkspaceEventsURL, "https://workspaceevents.googleapis.com"), "/"),
		http:   httpClient,
		emoji:  emoji,
		now:    time.Now,
		sleep:  sleep,
	}
	now := func() time.Time { return a.now() }
	a.oidcKeys = &jwt.KeySet{URL: googleOIDCKeysURL, Format: jwt.JWKS, Adapter: "gchat", HTTP: httpClient, MaxAge: time.Hour, Now: now}
	a.chatKeys = &jwt.KeySet{URL: chatKeysURL, Format: jwt.X509, Adapter: "gchat", HTTP: httpClient, MaxAge: time.Hour, Now: now}
	a.tokens = newTokenSource(cfg, httpClient, now)
	return a
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return "gchat" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string { return firstNonEmpty(a.cfg.UserName, "bot") }

// BotUserID implements chat.Adapter.
func (a *Adapter) BotUserID() string { return a.cfg.BotUserID }

// Initialize implements chat.Adapter. It checks the configuration.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	cfg := a.cfg
	if cfg.ProjectNumber == "" && cfg.EndpointURL == "" && cfg.PubSubAudience == "" && !cfg.DisableSignatureVerification {
		return errors.New("gchat: webhook verification needs ProjectNumber, EndpointURL or PubSubAudience; set DisableSignatureVerification to accept unverified requests")
	}
	if cfg.Token == nil {
		if len(cfg.Credentials) == 0 {
			return errors.New("gchat: Credentials or Token is required")
		}
		if err := a.tokens.load(cfg.Credentials); err != nil {
			return err
		}
	}
	if cfg.BotUserID != "" && !strings.HasPrefix(cfg.BotUserID, "users/") {
		return fmt.Errorf("gchat: BotUserID %q is not a users/{id} resource name", cfg.BotUserID)
	}
	if cfg.BotUserID == "" {
		host.Logger().Warn("gchat: BotUserID is not set: every app's message counts as the bot's own, and mentions of the bot are found by name only")
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	a.users = newUserCache(host.State())
	return nil
}

// ChannelID implements chat.Adapter: a thread's channel is its space,
// "gchat:spaces/{space}".
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	return "gchat:" + t.Space, nil
}

// IsDM implements chat.DMChecker.
func (a *Adapter) IsDM(threadID string) bool { return strings.HasSuffix(threadID, dmSuffix) }

// RenderMarkdown implements chat.Adapter.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return RenderMarkdown(root) }

// ThreadID identifies a Google Chat conversation.
type ThreadID struct {
	// Space is the space's resource name, "spaces/{space}".
	Space string
	// Thread is the thread's resource name, "spaces/{space}/threads/{thread}",
	// or "" for the space's top level and for direct messages.
	Thread string
	// DM marks a direct message space.
	DM bool
}

const dmSuffix = ":dm"

// String encodes the thread ID as "gchat:{space}:{base64url(thread)}", with
// ":dm" after it for a direct message. It is the same as the TypeScript
// SDK's.
func (t ThreadID) String() string {
	s := "gchat:" + t.Space
	if t.Thread != "" {
		s += ":" + base64.RawURLEncoding.EncodeToString([]byte(t.Thread))
	}
	if t.DM {
		s += dmSuffix
	}
	return s
}

// DecodeThreadID decodes a thread ID made by ThreadID.String. A channel ID,
// "gchat:{space}", decodes to the space's top level.
func DecodeThreadID(id string) (ThreadID, error) {
	rest, dm := strings.CutSuffix(id, dmSuffix)
	parts := strings.Split(rest, ":")
	// The names go into API paths, so they must be what they look like.
	if len(parts) < 2 || parts[0] != "gchat" || !spaceNamePattern.MatchString(parts[1]) {
		return ThreadID{}, fmt.Errorf("gchat: %q: %w", id, chat.ErrInvalidThreadID)
	}
	t := ThreadID{Space: parts[1], DM: dm}
	if len(parts) > 2 && parts[2] != "" {
		thread, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
		if err != nil {
			return ThreadID{}, fmt.Errorf("gchat: %q: %w", id, chat.ErrInvalidThreadID)
		}
		t.Thread = string(thread)
	}
	return t, nil
}

// conversationID returns the thread ID of a message in space: its thread,
// or for a direct message the space itself, so that all of a DM is one
// conversation, as OpenDM returns it.
func conversationID(space, thread string, dm bool) string {
	if dm {
		return ThreadID{Space: space, DM: true}.String()
	}
	return ThreadID{Space: space, Thread: thread}.String()
}

// messageNamePattern matches exactly "spaces/{space}/messages/{message}":
// no empty or dot segments, no query, fragment, escapes or slashes, so that
// a message name cannot resolve anywhere but where it appears to.
var messageNamePattern = regexp.MustCompile(`^(spaces/[A-Za-z0-9_-]+)/messages/[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$`)

// checkMessageInSpace reports an error unless messageID is a message name in
// the thread's space. Message names identify a message on their own, so
// this keeps a caller from pairing a thread it may use with a message of
// another space.
func checkMessageInSpace(threadID, messageID string) (ThreadID, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return t, err
	}
	m := messageNamePattern.FindStringSubmatch(messageID)
	if m == nil {
		return t, fmt.Errorf("gchat: %q is not a message name, spaces/{space}/messages/{message}", messageID)
	}
	if m[1] != t.Space {
		return t, fmt.Errorf("gchat: message %q is not in space %q of thread %q", messageID, t.Space, threadID)
	}
	return t, nil
}

// spaceOfChannel returns the space of a channel ID, "gchat:spaces/{space}".
func spaceOfChannel(channelID string) (string, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return "", fmt.Errorf("gchat: channel %q: %w", channelID, chat.ErrInvalidThreadID)
	}
	return t.Space, nil
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("gchat: adapter is not initialized")
	}
	return a.host, nil
}

// buttonEndpoint is the function card buttons call: EndpointURL, else the
// URL learnt from verified requests.
func (a *Adapter) buttonEndpoint() string {
	if a.cfg.EndpointURL != "" {
		return a.cfg.EndpointURL
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.endpoint
}

func trimTargetResource(s string) string {
	return strings.TrimPrefix(s, "//chat.googleapis.com/")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// sleep waits for d, or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
