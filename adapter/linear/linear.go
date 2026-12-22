// Package linear is the Linear adapter for chat-go: a bot that answers
// comments on Linear issues, or works as a Linear agent.
//
// The Adapter is the http.Handler for a Linear webhook. It runs in one of
// two modes:
//
//   - ModeComments (the default) takes part in issue comments. Every
//     top-level comment starts a thread, "linear:{issueID}:c:{commentID}",
//     and its replies belong to it. "linear:{issueID}" is the issue itself,
//     where the bot posts new top-level comments.
//   - ModeAgentSessions makes the bot a Linear agent: someone mentions or
//     delegates to it and Linear opens an agent session,
//     "linear:{issueID}:s:{sessionID}". Every prompt in it is a mention, the
//     bot's replies are agent activities, typing shows a thought, and a
//     streamed reply's task updates appear as actions. Activities cannot be
//     edited or deleted.
//
// An issue is a channel, "linear:{issueID}". Message IDs are comment IDs.
//
// The adapter speaks Linear's GraphQL API directly; GraphQL runs any other
// query with the adapter's credentials. It authenticates with an API key, an
// OAuth access token, a TokenSource, client credentials, or, for an app
// installed in many workspaces, the OAuth installation of the organization
// each webhook comes from.
//
// See https://linear.app/developers.
package linear

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/secret"
	"github.com/autonomousminds/chat-go/markdown"
)

// Mode is how the bot takes part in Linear.
type Mode string

// Modes.
const (
	// ModeComments takes part in issue comment threads.
	ModeComments Mode = "comments"
	// ModeAgentSessions works as a Linear agent, in agent sessions.
	ModeAgentSessions Mode = "agent-sessions"
)

// Config configures the adapter. Set exactly one of APIKey, AccessToken,
// TokenSource, ClientCredentials, or ClientID with ClientSecret.
type Config struct {
	// APIKey is a personal API key.
	APIKey string
	// AccessToken is an OAuth access token for one workspace.
	AccessToken string
	// TokenSource returns an OAuth access token for each API call, for
	// tokens that rotate and are cached elsewhere.
	TokenSource func(ctx context.Context) (string, error)
	// ClientCredentials gets the app's own token with the client credentials
	// grant, and renews it before it expires.
	ClientCredentials *ClientCredentials
	// ClientID and ClientSecret are an OAuth app installed in many
	// workspaces. HandleOAuthCallback saves each installation; webhooks use
	// the installation of the organization they come from, and ForOrganization
	// acts for one outside a webhook.
	ClientID     string
	ClientSecret string
	// EncryptionKey, 32 bytes as 64 hex or 44 base64 characters, encrypts
	// installation tokens in the state store with AES-256-GCM.
	EncryptionKey string

	// WebhookSecret is the webhook's signing secret. It, or VerifyWebhook,
	// is required.
	WebhookSecret string
	// VerifyWebhook replaces the signature check. It returns an error to
	// refuse the request.
	VerifyWebhook func(r *http.Request, body []byte) error

	// Mode is ModeComments when empty.
	Mode Mode
	// UserName is the bot's name, for @-mentions in comments. It is
	// "linear-bot" when empty.
	UserName string

	// APIURL replaces https://api.linear.app/graphql.
	APIURL string
	// TokenURL replaces https://api.linear.app/oauth/token.
	TokenURL string
	// HTTPClient makes API calls. Nil means a client with a 30-second
	// timeout.
	HTTPClient *http.Client
	// Emoji translates emoji placeholders and reactions. Nil means the
	// well-known emoji.
	Emoji *chat.EmojiResolver
}

// ClientCredentials are an OAuth app's ID and secret, for the client
// credentials grant.
type ClientCredentials struct {
	ClientID     string
	ClientSecret string
	// Scopes are requested with the token. Nil means read, write,
	// comments:create and issues:create, and app:mentionable in
	// ModeAgentSessions.
	Scopes []string
}

// Adapter is the Linear chat.Adapter. Create one with New.
type Adapter struct {
	cfg      Config
	mode     Mode
	apiURL   string
	tokenURL string
	http     *http.Client
	emoji    *chat.EmojiResolver
	key      []byte // EncryptionKey, decoded

	mu   sync.RWMutex
	host chat.Host
	// self is the bot user and organization of the configured credentials;
	// empty in multi-tenant mode.
	self identity

	// ccMu guards the client credentials token.
	ccMu     sync.Mutex
	ccToken  string
	ccExpiry time.Time
	// refreshMu serialises installation token refreshes, which rotate the
	// refresh token.
	refreshMu sync.Mutex

	posted postedComments
	// reactionNames holds the string Linear stored for each chat.Emoji the
	// bot reacted with: it renames standard emoji.
	reactionNames sync.Map

	now func() time.Time
}

var (
	_ chat.Adapter        = (*Adapter)(nil)
	_ chat.Streamer       = (*Adapter)(nil)
	_ chat.MessageFetcher = (*Adapter)(nil)
	_ chat.UserFetcher    = (*Adapter)(nil)
	_ chat.DMChecker      = (*Adapter)(nil)
)

// New returns a Linear adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	mode := cfg.Mode
	if mode == "" {
		mode = ModeComments
	}
	return &Adapter{
		cfg:      cfg,
		mode:     mode,
		apiURL:   firstNonEmpty(cfg.APIURL, "https://api.linear.app/graphql"),
		tokenURL: firstNonEmpty(cfg.TokenURL, "https://api.linear.app/oauth/token"),
		http:     httpClient,
		emoji:    emoji,
		now:      time.Now,
	}
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return "linear" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string { return firstNonEmpty(a.cfg.UserName, "linear-bot") }

// BotUserID implements chat.Adapter: the user ID of the configured
// credentials, or "" before Initialize has learnt it and in multi-tenant
// mode, where each organization's installation has its own.
func (a *Adapter) BotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.self.botUserID
}

// Traits implements chat.TraitsReporter: a user can stop the agent's reply
// in an agent session.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{TurnCancellation: a.mode == ModeAgentSessions}
}

// Initialize implements chat.Adapter. It checks the configuration, gets a
// client credentials token, and learns the bot's user and organization.
// Failing to learn them is only logged: it is retried when a webhook
// arrives, which fails until the bot can tell its own comments.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	if err := a.checkConfig(); err != nil {
		return err
	}
	if a.cfg.EncryptionKey != "" {
		key, err := secret.DecodeKey(a.cfg.EncryptionKey)
		if err != nil {
			return fmt.Errorf("linear: EncryptionKey: %w", err)
		}
		a.key = key
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	if a.cfg.ClientCredentials != nil {
		if _, err := a.clientCredentialsToken(ctx, true); err != nil {
			return err
		}
	}
	if a.multiTenant() {
		return nil
	}
	if err := a.learnIdentity(ctx); err != nil {
		host.Logger().WarnContext(ctx, "linear: could not fetch the bot user", "error", err)
	}
	return nil
}

func (a *Adapter) checkConfig() error {
	modes := 0
	for _, set := range []bool{
		a.cfg.APIKey != "", a.cfg.AccessToken != "", a.cfg.TokenSource != nil,
		a.cfg.ClientCredentials != nil, a.cfg.ClientID != "" || a.cfg.ClientSecret != "",
	} {
		if set {
			modes++
		}
	}
	switch {
	case modes == 0:
		return errors.New("linear: set APIKey, AccessToken, TokenSource, ClientCredentials, or ClientID and ClientSecret")
	case modes > 1:
		return errors.New("linear: set only one of APIKey, AccessToken, TokenSource, ClientCredentials, or ClientID and ClientSecret")
	case (a.cfg.ClientID == "") != (a.cfg.ClientSecret == ""):
		return errors.New("linear: ClientID and ClientSecret are required together")
	case a.cfg.ClientCredentials != nil && (a.cfg.ClientCredentials.ClientID == "" || a.cfg.ClientCredentials.ClientSecret == ""):
		return errors.New("linear: ClientCredentials needs a ClientID and a ClientSecret")
	case a.cfg.WebhookSecret == "" && a.cfg.VerifyWebhook == nil:
		return errors.New("linear: WebhookSecret or VerifyWebhook is required")
	case a.mode != ModeComments && a.mode != ModeAgentSessions:
		return fmt.Errorf("linear: unknown Mode %q", a.mode)
	}
	return nil
}

// ChannelID implements chat.Adapter: a thread's channel is its issue.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	return ThreadID{IssueID: t.IssueID}.String(), nil
}

// IsDM implements chat.DMChecker: Linear has no direct messages.
func (a *Adapter) IsDM(string) bool { return false }

// RenderMarkdown implements chat.Adapter: Linear comments are Markdown.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string {
	return strings.TrimSpace(markdown.String(root))
}

// StartTyping implements chat.TypingStarter. In an agent session it shows an
// ephemeral thought, the status or "Thinking..."; comment threads have no
// typing indicator.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, opts chat.TypingOptions) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if t.AgentSessionID == "" {
		return nil
	}
	_, err = a.createActivity(ctx, t.AgentSessionID, bodyContent("thought", firstNonEmpty(opts.Status, "Thinking...")), true)
	return err
}

// Stream implements chat.Streamer. In an agent session, text is sent as
// response activities as it becomes complete Markdown, task updates as
// actions (errors as error activities), and a plan title updates the
// session's plan. Comment threads are left to the Chat, which posts a
// comment and edits it as the text grows.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.AgentSessionID == "" {
		return nil, nil
	}
	return a.streamSession(ctx, t, threadID, chunks)
}

// ThreadID identifies a Linear conversation.
type ThreadID struct {
	// IssueID is the issue's UUID or identifier, such as "ENG-123".
	IssueID string
	// CommentID, when set, is the top-level comment whose replies form the
	// thread.
	CommentID string
	// AgentSessionID, when set, is an agent session on the issue.
	AgentSessionID string
}

// String encodes t as the TypeScript SDK does.
func (t ThreadID) String() string {
	s := "linear:" + t.IssueID
	if t.CommentID != "" {
		s += ":c:" + t.CommentID
	}
	if t.AgentSessionID != "" {
		s += ":s:" + t.AgentSessionID
	}
	return s
}

var threadPattern = regexp.MustCompile(`^linear:([^:]+)(?::c:([^:]+))?(?::s:([^:]+))?$`)

// DecodeThreadID parses a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	m := threadPattern.FindStringSubmatch(id)
	if m == nil {
		return ThreadID{}, fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, id)
	}
	return ThreadID{IssueID: m[1], CommentID: m[2], AgentSessionID: m[3]}, nil
}

// postedComments remembers the comments the adapter posted recently, by
// ID, with their thread, so that editing them while streaming needs no
// lookup to check that they belong to the thread.
type postedComments struct {
	mu  sync.Mutex
	ids map[string]string // comment ID -> thread ID
}

// maxPosted bounds postedComments; it is cleared when full.
const maxPosted = 1024

func (p *postedComments) add(commentID, threadID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ids == nil || len(p.ids) >= maxPosted {
		p.ids = make(map[string]string)
	}
	p.ids[commentID] = threadID
}

func (p *postedComments) in(commentID, threadID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ids[commentID] == threadID
}

func (a *Adapter) hostOrErr() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errNoHost
	}
	return a.host, nil
}

var errNoHost = errors.New("linear: adapter is not initialized")

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
