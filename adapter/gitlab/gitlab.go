// Package gitlab is the GitLab adapter for chat-go: a bot that takes part
// in merge request and issue comments.
//
// The Adapter is the http.Handler for a project or group webhook with
// "Comments" (and, for reactions, "Emoji events") enabled. Every comment
// belongs to its GitLab discussion, so a reply to a comment lands in the
// same thread as the comment:
//
//   - "gitlab:{projectID}:mr:{iid}" and "gitlab:{projectID}:issue:{iid}" are
//     a merge request or issue, where the bot posts new top-level comments;
//   - "gitlab:{projectID}:{mr|issue}:{iid}:{discussionID}" is a discussion,
//     where the bot replies.
//
// A project is a channel, "gitlab:{projectID}". Message IDs are note IDs.
// Internal notes, notes on confidential issues and system notes are never
// delivered, so a reply cannot repeat them where more people can read it.
// GitLab has no typing indicator, and a streamed reply is posted once it is
// complete.
package gitlab

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures the adapter.
type Config struct {
	// Token is a personal, project or group access token with the api
	// scope. Required.
	Token string

	// SigningToken is the webhook's signing token ("whsec_..."); requests
	// signed with it are accepted. SecretToken is the webhook's secret
	// token, sent in X-Gitlab-Token. One of them, or VerifyWebhook, is
	// required; with both, a signed request is checked by its signature.
	SigningToken string
	SecretToken  string
	// VerifyWebhook replaces both checks. It returns an error to refuse
	// the request.
	VerifyWebhook func(r *http.Request, body []byte) error

	// UserName is the bot's username, for @-mentions. By default it is the
	// token user's, from GET /user.
	UserName string
	// BotUserID is the bot's numeric user ID, to tell its own comments. By
	// default it is the token user's.
	BotUserID int64

	// APIURL replaces https://gitlab.com/api/v4, for a self-managed
	// instance.
	APIURL string
	// HTTPClient makes API calls. Nil means a client with a 30-second
	// timeout.
	HTTPClient *http.Client
	// Emoji translates emoji placeholders and award names. Nil means the
	// well-known emoji.
	Emoji *chat.EmojiResolver
}

// Adapter is the GitLab chat.Adapter. Create one with New.
type Adapter struct {
	cfg        Config
	api        string
	http       *http.Client
	emoji      *chat.EmojiResolver
	signingKey []byte
	secretHash [sha256.Size]byte

	mu   sync.RWMutex
	host chat.Host
	// userName is the bot's username, "" until known.
	userName string

	// botUserID is the bot's user ID, 0 until known.
	botUserID atomic.Int64
	// detectMu serialises GET /user; lastDetect rate-limits retries.
	detectMu   sync.Mutex
	lastDetect time.Time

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

// New returns a GitLab adapter. Errors in cfg are reported by Initialize.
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
		cfg:      cfg,
		api:      strings.TrimRight(firstNonEmpty(cfg.APIURL, "https://gitlab.com/api/v4"), "/"),
		http:     httpClient,
		emoji:    emoji,
		userName: cfg.UserName,
		now:      time.Now,
	}
	a.botUserID.Store(cfg.BotUserID)
	return a
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return "gitlab" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return firstNonEmpty(a.userName, "gitlab-bot")
}

// BotUserID implements chat.Adapter. It is "" until the ID is known.
func (a *Adapter) BotUserID() string {
	if id := a.botUserID.Load(); id != 0 {
		return strconv.FormatInt(id, 10)
	}
	return ""
}

// signingKeyPattern is the base64 of a 32-byte key.
var signingKeyPattern = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)

// Initialize implements chat.Adapter. It checks the configuration and
// learns the bot's user ID and username from GET /user unless both are
// configured; failing to is only logged, and retried when a comment arrives.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	if a.cfg.Token == "" {
		return errors.New("gitlab: Token is required")
	}
	if a.cfg.VerifyWebhook == nil {
		if a.cfg.SigningToken == "" && a.cfg.SecretToken == "" {
			return errors.New("gitlab: SigningToken, SecretToken or VerifyWebhook is required")
		}
		if a.cfg.SigningToken != "" {
			encoded := strings.TrimPrefix(a.cfg.SigningToken, "whsec_")
			if !signingKeyPattern.MatchString(encoded) {
				return errors.New("gitlab: SigningToken is not a GitLab signing token; copy the whsec_ value shown when it is generated")
			}
			a.signingKey, _ = base64.StdEncoding.DecodeString(encoded)
		}
		if a.cfg.SecretToken != "" {
			a.secretHash = sha256.Sum256([]byte(a.cfg.SecretToken))
		}
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	if err := a.detectBotUser(ctx); err != nil {
		host.Logger().WarnContext(ctx, "gitlab: could not learn the bot user; set Config.BotUserID and Config.UserName", "error", err)
	}
	return nil
}

// ChannelID implements chat.Adapter: a thread's channel is its project.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	return "gitlab:" + strconv.FormatInt(t.ProjectID, 10), nil
}

// IsDM implements chat.DMChecker: GitLab has no direct messages.
func (a *Adapter) IsDM(string) bool { return false }

// RenderMarkdown implements chat.Adapter: comments are GitLab Flavored
// Markdown.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string {
	return strings.TrimSpace(markdown.String(root))
}

// StartTyping implements chat.Adapter. GitLab has no typing indicator.
func (a *Adapter) StartTyping(context.Context, string, chat.TypingOptions) error { return nil }

// Stream implements chat.Streamer. GitLab refuses empty comments, so the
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

const (
	// detectCooldown is the least time between GET /user retries.
	detectCooldown = 30 * time.Second
	// detectTimeout bounds GET /user, which a webhook may wait on.
	detectTimeout = 5 * time.Second
)

// detectBotUser learns the bot's identity from the token's user while it is
// incomplete, at most once per detectCooldown. Webhooks that arrive
// meanwhile wait for the same lookup, so it outlives ctx.
func (a *Adapter) detectBotUser(ctx context.Context) error {
	a.detectMu.Lock()
	defer a.detectMu.Unlock()
	if a.hasIdentity() || a.now().Sub(a.lastDetect) < detectCooldown {
		return nil
	}
	a.lastDetect = a.now()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detectTimeout)
	defer cancel()
	var u User
	if _, err := a.request(ctx, "GET", "/user", nil, &u); err != nil {
		return err
	}
	a.learnBotUser(u)
	return nil
}

// learnBotUser fills in what is not yet known of the bot's identity from
// its own user.
func (a *Adapter) learnBotUser(u User) {
	a.botUserID.CompareAndSwap(0, u.ID)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.userName == "" {
		a.userName = u.Username
	}
}

// hasIdentity reports whether both the bot's user ID, to tell its own
// comments, and its username, to tell mentions, are known.
func (a *Adapter) hasIdentity() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botUserID.Load() != 0 && a.userName != ""
}

// knowsItself reports whether the bot can tell its own comments: it knows
// its user ID or was given its username.
func (a *Adapter) knowsItself() bool {
	return a.botUserID.Load() != 0 || a.cfg.UserName != ""
}

// isSelf reports whether u is the bot: by ID when known, else by the
// configured username.
func (a *Adapter) isSelf(u User) bool {
	if id := a.botUserID.Load(); id != 0 {
		return u.ID == id
	}
	return a.cfg.UserName != "" && strings.EqualFold(u.Username, a.cfg.UserName)
}

func (a *Adapter) hostOrErr() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errNoHost
	}
	return a.host, nil
}

var errNoHost = errors.New("gitlab: adapter is not initialized")

// ThreadID identifies a GitLab conversation.
type ThreadID struct {
	ProjectID int64
	// MergeRequest is set for a merge request; otherwise IID is an issue.
	MergeRequest bool
	IID          int64
	// DiscussionID, when set, is a discussion within it.
	DiscussionID string
}

// String encodes t as the TypeScript SDK does.
func (t ThreadID) String() string {
	kind := "issue"
	if t.MergeRequest {
		kind = "mr"
	}
	s := "gitlab:" + strconv.FormatInt(t.ProjectID, 10) + ":" + kind + ":" + strconv.FormatInt(t.IID, 10)
	if t.DiscussionID != "" {
		s += ":" + t.DiscussionID
	}
	return s
}

var threadPattern = regexp.MustCompile(`^gitlab:(\d{1,18}):(mr|issue):(\d{1,18})(?::([0-9a-f]+))?$`)

// DecodeThreadID parses a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	m := threadPattern.FindStringSubmatch(id)
	if m == nil {
		return ThreadID{}, fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, id)
	}
	project, _ := strconv.ParseInt(m[1], 10, 64)
	iid, _ := strconv.ParseInt(m[3], 10, 64)
	return ThreadID{ProjectID: project, MergeRequest: m[2] == "mr", IID: iid, DiscussionID: m[4]}, nil
}

// noteableType is the TypeScript SDK's name of the thread's kind.
func (t ThreadID) noteableType() string {
	if t.MergeRequest {
		return "merge_request"
	}
	return "issue"
}

// path is the API path of the merge request or issue.
func (t ThreadID) path() string {
	kind := "/issues/"
	if t.MergeRequest {
		kind = "/merge_requests/"
	}
	return "/projects/" + strconv.FormatInt(t.ProjectID, 10) + kind + strconv.FormatInt(t.IID, 10)
}

// notePath is the API path of a note of the thread.
func (t ThreadID) notePath(msgID string) (string, error) {
	if msgID == "" || strings.Trim(msgID, "0123456789") != "" || len(msgID) > 18 {
		return "", fmt.Errorf("%w: %q", ErrMessageID, msgID)
	}
	return t.path() + "/notes/" + msgID, nil
}

var channelPattern = regexp.MustCompile(`^gitlab:(\d{1,18})$`)

// decodeChannelID parses "gitlab:{projectID}".
func decodeChannelID(id string) (int64, error) {
	m := channelPattern.FindStringSubmatch(id)
	if m == nil {
		return 0, fmt.Errorf("%w: channel %q", chat.ErrInvalidThreadID, id)
	}
	return strconv.ParseInt(m[1], 10, 64)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
