// Package github is the GitHub adapter for chat-go: a bot that takes part
// in issue and pull request conversations.
//
// The Adapter is the http.Handler for the repository's or App's webhook.
// Subscribe it to the "Issues", "Issue comments" and "Pull request review
// comments" events with content type application/json. It answers in the
// conversation the event came from:
//
//   - "github:{owner}/{repo}:{number}" is a pull request's Conversation tab,
//   - "github:{owner}/{repo}:{number}:rc:{commentID}" is a review comment
//     thread on a line of its diff, named by the thread's first comment,
//   - "github:{owner}/{repo}:issue:{number}" is an issue. The message that
//     opened it has the thread ID as its message ID.
//
// A repository is a channel, "github:{owner}/{repo}". Message IDs are
// comment IDs. GitHub has no typing indicator, and a streamed reply is
// posted once it is complete.
//
// The bot authenticates with a personal access token, as a GitHub App
// (with one installation, or learning each repository's installation from
// its webhooks), or with installation tokens from a function.
package github

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures the adapter. Set one way to authenticate: Token,
// AppID with PrivateKey, or InstallationToken.
type Config struct {
	// Token is a personal access token (classic or fine-grained) with
	// access to issues and pull requests.
	Token string

	// AppID and PrivateKey (PEM) authenticate as a GitHub App. The key's
	// line breaks may be written "\n", as environment variables often are.
	AppID      string
	PrivateKey string
	// InstallationID is the App's installation, for an App installed once.
	// When zero, each repository's installation is learnt from its
	// webhooks and kept in the state store, so the App can be installed by
	// anyone; it then acts only on repositories that have sent a webhook.
	InstallationID int64

	// InstallationToken returns an installation access token for each
	// request, for tokens issued elsewhere (such as Vercel Connect).
	InstallationToken func(ctx context.Context) (string, error)

	// WebhookSecret is the webhook's secret; each request's
	// X-Hub-Signature-256 must match it. Required unless VerifyWebhook is
	// set.
	WebhookSecret string
	// VerifyWebhook replaces the signature check. It returns an error to
	// refuse the request.
	VerifyWebhook func(r *http.Request, body []byte) error

	// UserName is the bot's login, such as "my-bot" or "my-app[bot]", for
	// @-mentions; an App is also mentioned without "[bot]". Default
	// "github-bot".
	UserName string
	// BotUserID is the bot's numeric user ID, to tell its own comments. By
	// default it is fetched from GitHub, or with InstallationToken learnt
	// from the first comment or reaction the bot makes: set it then, or
	// the bot may answer its own comments until it has made one.
	BotUserID int64

	// APIURL replaces https://api.github.com, such as
	// "https://github.example.com/api/v3" for GitHub Enterprise Server.
	APIURL string
	// HTTPClient makes API calls. Nil means a client with a 30-second
	// timeout.
	HTTPClient *http.Client
	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// Adapter is the GitHub chat.Adapter. Create one with New.
type Adapter struct {
	cfg   Config
	api   string
	http  *http.Client
	emoji *chat.EmojiResolver
	key   *rsa.PrivateKey

	mu   sync.RWMutex
	host chat.Host

	// botUserID is the bot's user ID, 0 until known.
	botUserID atomic.Int64
	detecting semaphore

	tokensMu sync.Mutex
	tokens   map[int64]*installationToken

	now func() time.Time
}

var (
	_ chat.Adapter        = (*Adapter)(nil)
	_ chat.Streamer       = (*Adapter)(nil)
	_ chat.MessageFetcher = (*Adapter)(nil)
	_ chat.ThreadLister   = (*Adapter)(nil)
	_ chat.UserFetcher    = (*Adapter)(nil)
	_ chat.DMChecker      = (*Adapter)(nil)
)

// New returns a GitHub adapter. Errors in cfg are reported by Initialize.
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
		cfg:       cfg,
		api:       strings.TrimRight(firstNonEmpty(cfg.APIURL, "https://api.github.com"), "/"),
		http:      httpClient,
		emoji:     emoji,
		detecting: make(semaphore, 1),
		tokens:    map[int64]*installationToken{},
		now:       time.Now,
	}
	a.botUserID.Store(cfg.BotUserID)
	return a
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return "github" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string { return firstNonEmpty(a.cfg.UserName, "github-bot") }

// BotUserID implements chat.Adapter. It is "" until the ID is known.
func (a *Adapter) BotUserID() string {
	if id := a.botUserID.Load(); id != 0 {
		return strconv.FormatInt(id, 10)
	}
	return ""
}

// Initialize implements chat.Adapter. It checks the configuration and,
// except in multi-tenant mode, fetches the bot's user ID; failing to is
// only logged, as it is tried again when a comment arrives.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	if a.cfg.WebhookSecret == "" && a.cfg.VerifyWebhook == nil {
		return errors.New("github: WebhookSecret or VerifyWebhook is required")
	}
	modes := 0
	for _, set := range []bool{a.cfg.Token != "", a.cfg.AppID != "" || a.cfg.PrivateKey != "", a.cfg.InstallationToken != nil} {
		if set {
			modes++
		}
	}
	switch {
	case modes != 1:
		return errors.New("github: set one of Token, AppID with PrivateKey, or InstallationToken")
	case (a.cfg.AppID == "") != (a.cfg.PrivateKey == ""):
		return errors.New("github: AppID and PrivateKey go together")
	case a.cfg.InstallationID < 0:
		return fmt.Errorf("github: invalid InstallationID %d", a.cfg.InstallationID)
	}
	if a.cfg.PrivateKey != "" {
		key, err := jwt.ParsePrivateKey(strings.ReplaceAll(a.cfg.PrivateKey, `\n`, "\n"))
		if err != nil {
			return fmt.Errorf("github: PrivateKey: %w", err)
		}
		a.key = key
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	if !a.multiTenant() {
		if err := a.detectBotUserID(ctx, 0); err != nil {
			host.Logger().WarnContext(ctx, "github: could not learn the bot's user ID", "error", err)
		}
	}
	return nil
}

// ChannelID implements chat.Adapter: a thread's channel is its repository.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	return "github:" + t.Owner + "/" + t.Repo, nil
}

// IsDM implements chat.DMChecker: GitHub has no direct messages.
func (a *Adapter) IsDM(string) bool { return false }

// RenderMarkdown implements chat.Adapter: comments are GitHub Flavored
// Markdown.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string {
	return strings.TrimSpace(markdown.String(root))
}

// StartTyping implements chat.Adapter. GitHub has no typing indicator.
func (a *Adapter) StartTyping(context.Context, string, chat.TypingOptions) error { return nil }

// Stream implements chat.Streamer. GitHub rate-limits rapid edits, so the
// reply is posted once, when the stream ends.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	var text strings.Builder
	for chunk, err := range chunks {
		if err != nil {
			return nil, err
		}
		text.WriteString(chunk.Markdown)
	}
	return a.PostMessage(ctx, threadID, chat.Markdown(text.String()))
}

func (a *Adapter) hostOrErr() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errNoHost
	}
	return a.host, nil
}

// ThreadID identifies a GitHub conversation.
type ThreadID struct {
	Owner, Repo string
	// Number is the issue or pull request number.
	Number int
	// Issue marks an issue's thread; otherwise Number is a pull request.
	Issue bool
	// ReviewCommentID, for a pull request, is the first comment of a review
	// comment thread.
	ReviewCommentID int64
}

// String encodes t as the TypeScript SDK does.
func (t ThreadID) String() string {
	base := "github:" + t.Owner + "/" + t.Repo + ":"
	switch {
	case t.Issue:
		return base + "issue:" + strconv.Itoa(t.Number)
	case t.ReviewCommentID != 0:
		return base + strconv.Itoa(t.Number) + ":rc:" + strconv.FormatInt(t.ReviewCommentID, 10)
	}
	return base + strconv.Itoa(t.Number)
}

var threadPattern = regexp.MustCompile(`^github:([^/:]+)/([^/:]+):(?:(issue):)?([1-9]\d{0,9})(?::rc:([1-9]\d{0,18}))?$`)

// DecodeThreadID parses a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	m := threadPattern.FindStringSubmatch(id)
	if m == nil || m[3] != "" && m[5] != "" || !validName(m[1]) || !validName(m[2]) {
		return ThreadID{}, fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, id)
	}
	n, err := strconv.Atoi(m[4])
	if err != nil {
		return ThreadID{}, fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, id)
	}
	t := ThreadID{Owner: m[1], Repo: m[2], Number: n, Issue: m[3] != ""}
	if m[5] != "" {
		if t.ReviewCommentID, err = strconv.ParseInt(m[5], 10, 64); err != nil {
			return ThreadID{}, fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, id)
		}
	}
	return t, nil
}

// decodeChannelID parses "github:{owner}/{repo}".
func decodeChannelID(id string) (owner, repo string, err error) {
	rest, ok := strings.CutPrefix(id, "github:")
	owner, repo, found := strings.Cut(rest, "/")
	if !ok || !found || !validName(owner) || !validName(repo) || strings.ContainsAny(repo, "/:") || strings.Contains(owner, ":") {
		return "", "", fmt.Errorf("%w: channel %q", chat.ErrInvalidThreadID, id)
	}
	return owner, repo, nil
}

// validName reports whether s can be an owner's or repository's name: one
// that is a dot segment would change which API path a request goes to.
func validName(s string) bool { return s != "" && s != "." && s != ".." }

// commentID parses a message ID that is a comment ID.
func commentID(msgID string) (int64, error) {
	if msgID == "" || msgID[0] < '1' || msgID[0] > '9' {
		return 0, fmt.Errorf("%w: %q", ErrMessageID, msgID)
	}
	id, err := strconv.ParseInt(msgID, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q", ErrMessageID, msgID)
	}
	return id, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
