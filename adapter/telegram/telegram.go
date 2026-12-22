// Package telegram is the Telegram adapter for chat-go.
//
// Telegram delivers updates either to a webhook or through long polling.
// For a webhook, register its URL with setWebhook and a secret token, and
// mount the adapter there; for polling, run Adapter.RunPolling for as long
// as the bot should receive updates. Both feed the same handlers.
//
// A chat is one conversation, so the adapter locks per channel. Thread IDs
// are "telegram:{chatID}" for a chat, "telegram:{chatID}:{topicID}" for a
// forum topic and "telegram:biz:{connectionID}:{chatID}" for a chat of a
// connected Telegram Business account. Message IDs are
// "{chatID}:{messageID}".
//
// The Bot API cannot read chat history, so the Chat records each thread's
// messages in its state store unless Config.DisableThreadHistory is set.
//
// See https://core.telegram.org/bots/api
package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	// BotToken is the token from @BotFather. Required unless TokenFunc is
	// set.
	BotToken string
	// TokenFunc returns the bot token for each request, for tokens that
	// rotate. It replaces BotToken.
	TokenFunc func(ctx context.Context) (string, error)
	// SecretToken is the secret_token given to setWebhook; webhook requests
	// must carry it. Webhook requests are refused unless it is set or
	// AllowUnverifiedWebhooks is.
	SecretToken string
	// AllowUnverifiedWebhooks accepts webhook requests without a secret
	// token. Anyone who learns the URL can then post updates.
	AllowUnverifiedWebhooks bool

	// AllowedUserIDs, when not empty, are the only users whose updates the
	// adapter handles.
	AllowedUserIDs []string
	// UserName is the bot's username, without "@". By default it is learnt
	// from getMe.
	UserName string
	// MentionOnReply counts a reply to one of the bot's messages as a
	// mention, as Telegram users continue a conversation by replying.
	MentionOnReply bool
	// BusinessMode handles messages of Telegram Business accounts connected
	// to the bot.
	BusinessMode bool

	// LongMessages is what PostMessage does with text over Telegram's
	// limit: LongMessagesTruncate (the default) or LongMessagesSplit.
	LongMessages LongMessageMode
	// NativeStreaming streams replies in private chats as Telegram drafts,
	// which the user sees grow in place, instead of posting a message and
	// editing it.
	NativeStreaming bool
	// StreamingEditInterval is the least time between edits of a streamed
	// message. Zero means 1.1 seconds in private chats and 3.1 seconds in
	// groups, Telegram's rate limits; a negative value removes the floor.
	StreamingEditInterval time.Duration
	// DisableThreadHistory stops the Chat recording messages in its state
	// store, for apps that keep their own transcript. Thread.Messages then
	// returns only what this process has cached.
	DisableThreadHistory bool

	// APIURL replaces https://api.telegram.org, for a local Bot API server
	// or tests.
	APIURL string
	// HTTPClient makes API calls. Nil means a client with a 60-second
	// timeout, above the long-polling wait.
	HTTPClient *http.Client
	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// LongMessageMode is how text over Telegram's length limit is posted.
type LongMessageMode int

const (
	// LongMessagesTruncate cuts the text at the limit and ends it with an
	// ellipsis.
	LongMessagesTruncate LongMessageMode = iota
	// LongMessagesSplit posts the whole text as consecutive messages, each
	// within the limit, broken at block, line or word boundaries with the
	// formatting kept. Only the first replies to a message, and PostMessage
	// returns the last. Parts are paced a second apart in private chats and
	// three in groups; once one is delivered, a rate-limited part is sent
	// again after the wait Telegram asks for (up to three tries, 30 seconds
	// a wait and 60 seconds a post). It applies to text; cards, captions and
	// edits are still truncated.
	LongMessagesSplit
)

// Adapter is the Telegram chat.Adapter. Create one with New.
type Adapter struct {
	cfg     Config
	api     string
	http    *http.Client
	emoji   *chat.EmojiResolver
	allowed map[string]bool

	mu        sync.RWMutex
	host      chat.Host
	botUserID string
	userName  string
	// scope keys webhook deduplication by bot, hashed from its user ID so
	// it survives token rotation without exposing the token.
	scope string
	// mention matches "@userName" in text; mentionFor is the name it was
	// built for.
	mention    *regexp.Regexp
	mentionFor string

	// identity serialises getMe calls.
	identity sync.Mutex

	cache *messageCache
	// richOff is set once the Bot API refuses rich messages.
	richOff atomic.Bool
	draftID atomic.Int64

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.TraitsReporter       = (*Adapter)(nil)
	_ chat.Replier              = (*Adapter)(nil)
	_ chat.Streamer             = (*Adapter)(nil)
	_ chat.MessageFetcher       = (*Adapter)(nil)
	_ chat.ChannelPoster        = (*Adapter)(nil)
	_ chat.ChannelFetcher       = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.UserFetcher          = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns a Telegram adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	var allowed map[string]bool
	for _, id := range cfg.AllowedUserIDs {
		if id = strings.TrimSpace(id); id != "" {
			if allowed == nil {
				allowed = map[string]bool{}
			}
			allowed[id] = true
		}
	}
	a := &Adapter{
		cfg:      cfg,
		api:      strings.TrimRight(firstNonEmpty(cfg.APIURL, "https://api.telegram.org"), "/"),
		http:     httpClient,
		emoji:    emoji,
		allowed:  allowed,
		userName: normalizeUserName(cfg.UserName),
		cache:    newMessageCache(defaultCachePerThread, defaultCacheTotal),
		now:      time.Now,
		sleep:    sleep,
	}
	a.draftID.Store(max(1, time.Now().UnixMilli()%2147483647))
	return a
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return "telegram" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID implements chat.Adapter. It is "" until getMe has answered.
func (a *Adapter) BotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botUserID
}

// Traits implements chat.TraitsReporter: a Telegram chat is one
// conversation, and its history is recorded by the Chat.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{LockScope: chat.LockChannel, PersistThreadHistory: !a.cfg.DisableThreadHistory}
}

// Initialize implements chat.Adapter. It checks the configuration and asks
// Telegram who the bot is. When Telegram cannot be reached the adapter
// starts anyway and asks again on the first update.
func (a *Adapter) Initialize(ctx context.Context, host chat.Host) error {
	switch {
	case a.cfg.BotToken == "" && a.cfg.TokenFunc == nil:
		return errors.New("telegram: BotToken or TokenFunc is required")
	case a.cfg.LongMessages != LongMessagesTruncate && a.cfg.LongMessages != LongMessagesSplit:
		return fmt.Errorf("telegram: unknown LongMessages mode %d", a.cfg.LongMessages)
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	if err := a.ensureIdentity(ctx); err != nil {
		host.Logger().Warn("telegram: could not fetch the bot's identity; retrying on the first update", "error", err)
	}
	return nil
}

// ensureIdentity learns the bot's user ID and username from getMe, once.
func (a *Adapter) ensureIdentity(ctx context.Context) error {
	a.identity.Lock()
	defer a.identity.Unlock()
	if a.webhookScope() != "" {
		return nil
	}
	var me User
	if err := a.call(ctx, "getMe", nil, &me); err != nil {
		return err
	}
	id := strconv.FormatInt(me.ID, 10)
	sum := sha256.Sum256([]byte(id))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.botUserID = id
	a.scope = hex.EncodeToString(sum[:])
	if a.cfg.UserName == "" && me.Username != "" {
		a.userName = normalizeUserName(me.Username)
	}
	return nil
}

func (a *Adapter) webhookScope() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.scope
}

func (a *Adapter) hostOrNil() chat.Host {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.host
}

// ChannelID implements chat.Adapter. A forum topic's channel is its chat;
// a business chat is its own channel, separate from the customer's direct
// chat with the bot.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := resolveThreadID(threadID)
	if err != nil {
		return "", err
	}
	if t.BusinessConnectionID != "" {
		return t.String(), nil
	}
	return ThreadID{ChatID: t.ChatID}.String(), nil
}

// IsDM implements chat.DMChecker. Private chats have positive IDs; groups
// and channels negative ones or, when public, an "@name".
func (a *Adapter) IsDM(threadID string) bool {
	t, err := resolveThreadID(threadID)
	return err == nil && !strings.HasPrefix(t.ChatID, "-") && !strings.HasPrefix(t.ChatID, "@")
}

// OpenDM implements chat.DMOpener. A private chat's ID is the user's ID;
// the user must have started the bot before it can write to them.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	if id, err := strconv.ParseInt(userID, 10, 64); err != nil || id <= 0 {
		return "", fmt.Errorf("telegram: %q is not a user ID", userID)
	}
	return ThreadID{ChatID: userID}.String(), nil
}

// RenderMarkdown implements chat.Adapter, as MarkdownV2.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return RenderMarkdown(root) }

// ThreadID identifies a Telegram conversation.
type ThreadID struct {
	// ChatID is the chat's ID, negative for groups and channels.
	ChatID string
	// TopicID is the forum topic (message_thread_id), or zero.
	TopicID int64
	// BusinessConnectionID is set for a chat of a connected business
	// account.
	BusinessConnectionID string
}

// String encodes t as a thread ID.
func (t ThreadID) String() string {
	switch {
	case t.BusinessConnectionID != "":
		return "telegram:biz:" + t.BusinessConnectionID + ":" + t.ChatID
	case t.TopicID != 0:
		return "telegram:" + t.ChatID + ":" + strconv.FormatInt(t.TopicID, 10)
	}
	return "telegram:" + t.ChatID
}

// DecodeThreadID parses a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	parts := strings.Split(id, ":")
	bad := fmt.Errorf("%w: %q is not a Telegram thread ID", chat.ErrInvalidThreadID, id)
	if parts[0] != "telegram" || len(parts) < 2 {
		return ThreadID{}, bad
	}
	if parts[1] == "biz" {
		if len(parts) != 4 || parts[2] == "" || parts[3] == "" {
			return ThreadID{}, bad
		}
		return ThreadID{ChatID: parts[3], BusinessConnectionID: parts[2]}, nil
	}
	if len(parts) > 3 || parts[1] == "" {
		return ThreadID{}, bad
	}
	t := ThreadID{ChatID: parts[1]}
	if len(parts) == 3 && parts[2] != "" {
		topic, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return ThreadID{}, bad
		}
		t.TopicID = topic
	}
	return t, nil
}

// resolveThreadID decodes a thread ID, or takes a bare chat ID, a number or
// an @username, as the chat's thread.
func resolveThreadID(id string) (ThreadID, error) {
	if strings.HasPrefix(id, "telegram:") {
		return DecodeThreadID(id)
	}
	if _, err := strconv.ParseInt(id, 10, 64); err != nil && (len(id) < 2 || id[0] != '@' || strings.Contains(id, ":")) {
		return ThreadID{}, fmt.Errorf("%w: %q is not a Telegram chat", chat.ErrInvalidThreadID, id)
	}
	return ThreadID{ChatID: id}, nil
}

// target returns the Bot API fields that address the thread.
func (t ThreadID) target() map[string]any {
	m := map[string]any{"chat_id": t.ChatID}
	if t.TopicID != 0 {
		m["message_thread_id"] = t.TopicID
	}
	if t.BusinessConnectionID != "" {
		m["business_connection_id"] = t.BusinessConnectionID
	}
	return m
}

// threadOf returns the thread a message belongs to. sentTo is the thread
// a sent message was posted to: it supplies the business connection, and
// the topic when the response does not name one.
func threadOf(m *Message, sentTo *ThreadID) ThreadID {
	t := ThreadID{ChatID: strconv.FormatInt(m.Chat.ID, 10), TopicID: topicID(m)}
	if sentTo != nil {
		if t.TopicID == 0 {
			t.TopicID = sentTo.TopicID
		}
		t.BusinessConnectionID = sentTo.BusinessConnectionID
	}
	return t
}

// topicID returns the forum topic of a message, or zero. Outside forums
// Telegram also sets message_thread_id on replies, naming the root of the
// reply chain; that is not a topic, so the reply stays in the chat's
// thread.
func topicID(m *Message) int64 {
	if m.IsTopicMessage {
		return m.MessageThreadID
	}
	return 0
}

// messageID encodes a message ID.
func messageID(chatID string, id int64) string {
	return chatID + ":" + strconv.FormatInt(id, 10)
}

var messageIDPattern = regexp.MustCompile(`^([^:]+):(\d+)$`)

// decodeMessageID parses "{chatID}:{messageID}", or a bare message ID in
// chatID's chat, and checks that it belongs to chatID.
func decodeMessageID(id, chatID string) (int64, error) {
	if m := messageIDPattern.FindStringSubmatch(id); m != nil {
		if chatID != "" && m[1] != chatID {
			return 0, fmt.Errorf("%w: %q is not in chat %s", ErrMessageID, id, chatID)
		}
		return strconv.ParseInt(m[2], 10, 64)
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || chatID == "" || n < 0 {
		return 0, fmt.Errorf("%w: %q", ErrMessageID, id)
	}
	return n, nil
}

func normalizeUserName(s string) string {
	s = strings.TrimSpace(strings.TrimLeft(s, "@"))
	if s == "" {
		return "bot"
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// sleep waits for d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
