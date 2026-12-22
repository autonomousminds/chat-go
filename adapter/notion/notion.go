// Package notion is the Notion adapter for chat-go: a bot that answers
// comments on Notion pages.
//
// The Adapter is the http.Handler for a Notion connection's webhook
// subscription to comment events. Each Notion discussion is a thread:
//
//   - "notion:{pageID}" is a page, where the bot starts new page
//     discussions;
//   - "notion:{pageID}:{discussionID}" is a discussion, where the bot
//     replies;
//   - "notion:{pageID}:block:{blockID}" starts a discussion on one block of
//     the page.
//
// A page is a channel, "notion:{pageID}". IDs are lowercase hyphenated
// UUIDs. Message IDs are comment IDs.
//
// Notion connections cannot be @-mentioned in the comment composer, so by
// default a comment that writes "@{UserName}" in plain text is a mention;
// Config.MentionMode can treat every comment, or comments with a keyword, as
// mentions instead.
//
// Comments are plain inline Markdown: headings become bold, and lists,
// tables, quotes and code blocks are flattened. Long messages are split
// over several comments in the discussion, and up to three files are
// attached through Notion's File Uploads API. Notion has no reactions or
// typing indicator; a streamed reply is posted and then edited at most
// every 1.5 seconds. All API calls share a budget of three requests a
// second, Notion's average limit, and are retried after a 429.
//
// See https://developers.notion.com.
package notion

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// Version is the Notion-Version the adapter is written and tested against.
const Version = "2026-03-11"

// MentionMode decides which comments are mentions of the bot.
type MentionMode string

// Mention modes.
const (
	// MentionText takes a comment that writes "@{UserName}" or
	// "@{BotUserID}" in plain text as a mention.
	MentionText MentionMode = "mention"
	// MentionAll takes every comment that is not the bot's as a mention.
	MentionAll MentionMode = "all-comments"
	// MentionKeyword takes a comment with one of Config.Keywords, as a whole
	// word in any case, as a mention, and otherwise looks for "@{UserName}".
	MentionKeyword MentionMode = "keyword"
)

// Config configures the adapter.
type Config struct {
	// Token is the connection's access token. It, or TokenSource, is
	// required.
	Token string
	// TokenSource returns the access token for each API call, for tokens
	// that rotate and are cached elsewhere.
	TokenSource func(ctx context.Context) (string, error)

	// VerificationToken is the token Notion sent when the webhook
	// subscription was created; it signs every event. Until it is set,
	// events are refused with 401 and only the one-time verification
	// request is accepted.
	VerificationToken string
	// OnVerificationToken receives the token of the one-time verification
	// request, to paste into Notion and VerificationToken. Nil means it is
	// logged at warning level. Notion does not sign that request, so anyone
	// who knows the webhook's URL can send one: do not trust the token
	// without a person who expects it.
	OnVerificationToken func(ctx context.Context, token string)

	// UserName is the bot's name, for "@" mentions. It is "notion-bot" when
	// empty.
	UserName string
	// MentionMode is MentionText when empty.
	MentionMode MentionMode
	// Keywords are matched in MentionKeyword mode.
	Keywords []string

	// StreamingEditInterval is the least time between edits of a streamed
	// reply; it is 1.5 seconds when zero, and never less than the Chat's
	// update interval.
	StreamingEditInterval time.Duration
	// ExternalURLPollDelays are the waits between checks of an attachment
	// Notion imports from a URL; nil means 0, 5 and 10 seconds. When the
	// import is not done after the last check, the URL is linked instead.
	ExternalURLPollDelays []time.Duration
	// RequestsPerSecond caps API calls; zero means 3, Notion's average
	// limit for a connection.
	RequestsPerSecond float64

	// NotionVersion replaces Version, at the caller's risk.
	NotionVersion string
	// APIURL replaces https://api.notion.com/v1.
	APIURL string
	// HTTPClient makes API calls. Nil means a client with a 30-second
	// timeout.
	HTTPClient *http.Client
	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// Adapter is the Notion chat.Adapter. Create one with New.
type Adapter struct {
	cfg        Config
	api        string
	version    string
	http       *http.Client
	emoji      *chat.EmojiResolver
	limiter    *limiter
	pollDelays []time.Duration
	keywords   []*regexp.Regexp

	mu          sync.RWMutex
	host        chat.Host
	botUserID   string
	workspaceID string

	// recent holds the comments the adapter posted in the last five
	// minutes, which are the bot's even when Notion names another author.
	recent ttlSet
	// blockPages, discussionPages and discussionBlocks cache where each
	// block and discussion is; the Chat's state store keeps them too.
	blockPages       sync.Map // block ID -> page ID
	discussionPages  sync.Map // discussion ID -> page ID
	discussionBlocks sync.Map // discussion ID -> block ID, for inline discussions
	// misses holds discussions recently not found on a page, so that a
	// wrong thread ID does not list the page's comments each time.
	misses ttlSet

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

var (
	_ chat.Adapter        = (*Adapter)(nil)
	_ chat.Streamer       = (*Adapter)(nil)
	_ chat.MessageFetcher = (*Adapter)(nil)
	_ chat.DMChecker      = (*Adapter)(nil)
)

// New returns a Notion adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	rps := cfg.RequestsPerSecond
	if rps <= 0 {
		rps = 3
	}
	delays := cfg.ExternalURLPollDelays
	if delays == nil {
		delays = []time.Duration{0, 5 * time.Second, 10 * time.Second}
	}
	a := &Adapter{
		cfg:        cfg,
		api:        strings.TrimRight(firstNonEmpty(cfg.APIURL, "https://api.notion.com/v1"), "/"),
		version:    firstNonEmpty(cfg.NotionVersion, Version),
		http:       httpClient,
		emoji:      emoji,
		pollDelays: delays,
		now:        time.Now,
		sleep:      sleepContext,
	}
	a.limiter = newLimiter(rps, a)
	for _, k := range cfg.Keywords {
		if k = strings.TrimSpace(k); k != "" {
			a.keywords = append(a.keywords, regexp.MustCompile(`(?i)`+regexp.QuoteMeta(k)))
		}
	}
	return a
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return "notion" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string { return firstNonEmpty(a.cfg.UserName, "notion-bot") }

// BotUserID implements chat.Adapter: the connection's bot user, known
// after Initialize.
func (a *Adapter) BotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botUserID
}

// WorkspaceID returns the ID of the connection's workspace, known after
// Initialize.
func (a *Adapter) WorkspaceID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.workspaceID
}

// Initialize implements chat.Adapter. It checks the configuration and
// learns the bot user from GET /users/me, which must succeed.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	switch {
	case a.cfg.Token == "" && a.cfg.TokenSource == nil:
		return errors.New("notion: Token or TokenSource is required")
	case a.cfg.Token != "" && a.cfg.TokenSource != nil:
		return errors.New("notion: set only one of Token and TokenSource")
	}
	switch a.cfg.MentionMode {
	case "", MentionText, MentionAll, MentionKeyword:
	default:
		return fmt.Errorf("notion: unknown MentionMode %q", a.cfg.MentionMode)
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	var me struct {
		ID  string `json:"id"`
		Bot struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"bot"`
	}
	if err := a.request(ctx, http.MethodGet, "/users/me", nil, &me); err != nil {
		return fmt.Errorf("notion: fetching the bot user: %w", err)
	}
	a.mu.Lock()
	a.botUserID, a.workspaceID = me.ID, me.Bot.WorkspaceID
	a.mu.Unlock()
	if a.cfg.VerificationToken == "" {
		host.Logger().WarnContext(ctx, "notion: VerificationToken is not set; webhook events are refused until it is")
	}
	return nil
}

// ChannelID implements chat.Adapter: a thread's channel is its page.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	return ThreadID{PageID: t.PageID}.String(), nil
}

// IsDM implements chat.DMChecker: Notion has no direct messages.
func (a *Adapter) IsDM(string) bool { return false }

// RenderMarkdown implements chat.Adapter: comments take inline Markdown,
// with equations between dollar signs, as in "$x^2$".
func (a *Adapter) RenderMarkdown(root *markdown.Root) string {
	return escapeDollars(flattenMarkdown(strings.TrimSpace(markdown.String(root))))
}

// StartTyping implements chat.Adapter. Notion has no typing indicator.
func (a *Adapter) StartTyping(context.Context, string, chat.TypingOptions) error { return nil }

// AddReaction implements chat.Adapter. Notion has no reactions on
// comments: it returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) AddReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("notion", "reactions")
}

// RemoveReaction implements chat.Adapter, as AddReaction.
func (a *Adapter) RemoveReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("notion", "reactions")
}

// ThreadID identifies a Notion conversation. Its IDs are UUIDs, normalized
// to lowercase and hyphenated by String and DecodeThreadID.
type ThreadID struct {
	PageID string
	// DiscussionID, when set, is a discussion on the page.
	DiscussionID string
	// BlockID, when set without DiscussionID, is a block of the page to
	// start a discussion on.
	BlockID string
}

// String encodes t as the TypeScript SDK does. A DiscussionID wins over a
// BlockID.
func (t ThreadID) String() string {
	s := "notion:" + normalizeOrKeep(t.PageID)
	switch {
	case t.DiscussionID != "":
		s += ":" + normalizeOrKeep(t.DiscussionID)
	case t.BlockID != "":
		s += ":block:" + normalizeOrKeep(t.BlockID)
	}
	return s
}

// DecodeThreadID parses a thread ID made by ThreadID.String, with UUIDs in
// either form.
func DecodeThreadID(id string) (ThreadID, error) {
	parts := strings.Split(id, ":")
	bad := fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, id)
	if parts[0] != "notion" || len(parts) < 2 || len(parts) > 4 || len(parts) == 4 && parts[2] != "block" {
		return ThreadID{}, bad
	}
	ids := make([]string, 0, 2)
	for _, p := range []string{parts[1], parts[len(parts)-1]} {
		u, err := NormalizeID(p)
		if err != nil {
			return ThreadID{}, bad
		}
		ids = append(ids, u)
	}
	switch len(parts) {
	case 2:
		return ThreadID{PageID: ids[0]}, nil
	case 3:
		return ThreadID{PageID: ids[0], DiscussionID: ids[1]}, nil
	}
	return ThreadID{PageID: ids[0], BlockID: ids[1]}, nil
}

// PageURL returns the notion.so link of a thread's page, opened at its
// discussion when it has one.
func PageURL(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	u := "https://www.notion.so/" + strings.ReplaceAll(t.PageID, "-", "")
	if t.DiscussionID != "" {
		u += "?d=" + t.DiscussionID
	}
	return u, nil
}

var compactUUID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// NormalizeID returns a Notion UUID in lowercase hyphenated form, from
// either that form or the compact one in Notion URLs.
func NormalizeID(id string) (string, error) {
	c := strings.ToLower(strings.ReplaceAll(id, "-", ""))
	if !compactUUID.MatchString(c) {
		return "", fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return c[:8] + "-" + c[8:12] + "-" + c[12:16] + "-" + c[16:20] + "-" + c[20:], nil
}

func normalizeOrKeep(id string) string {
	if u, err := NormalizeID(id); err == nil {
		return u
	}
	return id
}

func (a *Adapter) hostOrErr() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errNoHost
	}
	return a.host, nil
}

var errNoHost = errors.New("notion: adapter is not initialized")

// ttlSet is a set whose entries expire.
type ttlSet struct {
	mu sync.Mutex
	m  map[string]time.Time
}

// add adds key until now+ttl, and drops the entries that have expired.
func (s *ttlSet) add(key string, now time.Time, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]time.Time)
	}
	for k, t := range s.m {
		if !now.Before(t) {
			delete(s.m, k)
		}
	}
	s.m[key] = now.Add(ttl)
}

func (s *ttlSet) has(key string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[key]
	return ok && now.Before(t)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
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
