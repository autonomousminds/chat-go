// Package discord is the Discord adapter for chat-go.
//
// Discord delivers two kinds of events. Interactions (slash commands,
// button presses and select changes) arrive on the app's Interactions
// Endpoint URL, signed with Ed25519; mount the adapter as that endpoint.
// Messages and reactions arrive only over the Gateway, a WebSocket the bot
// keeps open: run Adapter.RunGateway for as long as the bot should receive
// them. The endpoint also accepts Gateway events that a separate listener
// forwards, in the TypeScript SDK's format.
//
// A mention of the bot in a channel starts a Discord thread on the
// mentioning message, and the conversation continues there. Thread IDs are
// "discord:{guild}:{channel}" for a channel and
// "discord:{guild}:{channel}:{thread}" for a thread in it; direct messages
// use the guild "@me".
//
// See https://discord.com/developers/docs/intro
package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures the adapter.
type Config struct {
	// BotToken authenticates API calls and the Gateway. Required.
	BotToken string
	// ApplicationID is the app's ID, which is also its bot user's ID.
	// Required.
	ApplicationID string
	// PublicKey is the app's Ed25519 public key in hex, from the Developer
	// Portal. Interaction requests must be signed with it. Required unless
	// VerifyRequest is set.
	PublicKey string
	// VerifyRequest replaces the signature check of interaction requests.
	// It returns an error to refuse the request.
	VerifyRequest func(r *http.Request, body []byte) error

	// ContentFormat is how cards are drawn: ContentEmbeds (the default) or
	// ContentComponentsV2.
	ContentFormat ContentFormat
	// InteractionFlags returns the flags of the deferred response to a slash
	// command, such as FlagEphemeral to answer only the user. Nil means none.
	InteractionFlags func(InteractionContext) int

	// MentionRoleIDs are roles whose mention counts as a mention of the bot.
	MentionRoleIDs []string
	// RespondToChannelIDs are channels where every message from a person
	// counts as a mention of the bot.
	RespondToChannelIDs []string
	// RespondToGlobalMentions makes @everyone and @here count as mentions.
	RespondToGlobalMentions bool

	// UserName is the bot's name, matched in "@name" mentions. Default "bot".
	UserName string
	// APIURL replaces https://discord.com/api/v10, for tests.
	APIURL string
	// GatewayURL replaces the Gateway URL Discord returns, for tests.
	GatewayURL string
	// HTTPClient makes API calls. Nil means a client with a 30-second
	// timeout.
	HTTPClient *http.Client
	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// ContentFormat is how the adapter draws cards.
type ContentFormat int

const (
	// ContentEmbeds draws a card as an embed with button rows under it.
	ContentEmbeds ContentFormat = iota
	// ContentComponentsV2 draws a card as a Components v2 container, which
	// also holds selects, images and sections.
	ContentComponentsV2
)

// FlagEphemeral, returned by Config.InteractionFlags, makes the answer to a
// slash command visible only to the user who ran it.
const FlagEphemeral = flagEphemeral

// InteractionContext describes a slash command to Config.InteractionFlags.
type InteractionContext struct {
	// ChannelID is the conversation the command was run in.
	ChannelID string
	// Command is the command path, such as "/project issue create".
	Command string
	// Text is the command's option values, joined by spaces.
	Text        string
	User        User
	Interaction *Interaction
}

// Adapter is the Discord chat.Adapter. Create one with New.
type Adapter struct {
	cfg       Config
	api       string
	http      *http.Client
	emoji     *chat.EmojiResolver
	publicKey ed25519.PublicKey

	// channels caches channels' parents, to tell threads from channels.
	channels channelCache

	mu   sync.RWMutex
	host chat.Host

	now func() time.Time
	// handshakeTimeout bounds the opening of a Gateway connection.
	handshakeTimeout time.Duration
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.ChannelPoster        = (*Adapter)(nil)
	_ chat.ChannelFetcher       = (*Adapter)(nil)
	_ chat.ThreadLister         = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.UserFetcher          = (*Adapter)(nil)
	_ chat.Mentioner            = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns a Discord adapter. Errors in cfg are reported by Initialize.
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
		cfg:              cfg,
		api:              strings.TrimRight(firstNonEmpty(cfg.APIURL, "https://discord.com/api/v10"), "/"),
		http:             httpClient,
		emoji:            emoji,
		now:              time.Now,
		handshakeTimeout: 30 * time.Second,
	}
	a.channels.now = func() time.Time { return a.now() }
	return a
}

// Name implements chat.Adapter.
func (a *Adapter) Name() string { return "discord" }

// UserName implements chat.Adapter.
func (a *Adapter) UserName() string { return firstNonEmpty(a.cfg.UserName, "bot") }

// BotUserID implements chat.Adapter: a bot's user ID is its application ID.
func (a *Adapter) BotUserID() string { return a.cfg.ApplicationID }

// Initialize implements chat.Adapter. It checks the configuration.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	switch {
	case a.cfg.BotToken == "":
		return errors.New("discord: BotToken is required")
	case a.cfg.ApplicationID == "":
		return errors.New("discord: ApplicationID is required")
	case a.cfg.ContentFormat != ContentEmbeds && a.cfg.ContentFormat != ContentComponentsV2:
		return fmt.Errorf("discord: unknown ContentFormat %d", a.cfg.ContentFormat)
	}
	if a.cfg.VerifyRequest == nil {
		key, err := hex.DecodeString(strings.TrimSpace(a.cfg.PublicKey))
		if err != nil || len(key) != ed25519.PublicKeySize {
			return errors.New("discord: PublicKey must be the app's 64-character hex Ed25519 key, or VerifyRequest set")
		}
		a.publicKey = key
	}
	a.mu.Lock()
	a.host = host
	a.mu.Unlock()
	return nil
}

// ChannelID implements chat.Adapter: a thread's channel is its parent
// channel.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	return ThreadID{Guild: t.Guild, Channel: t.Channel}.String(), nil
}

// IsDM implements chat.DMChecker.
func (a *Adapter) IsDM(threadID string) bool {
	t, err := DecodeThreadID(threadID)
	return err == nil && t.Guild == dmGuild
}

// MentionUser implements chat.Mentioner.
func (a *Adapter) MentionUser(userID string) string { return "<@" + userID + ">" }

// RenderMarkdown implements chat.Adapter.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return RenderMarkdown(root) }

// ThreadID identifies a Discord conversation.
type ThreadID struct {
	// Guild is the server's ID, or "@me" for a direct message.
	Guild string
	// Channel is the channel's ID; for a thread, its parent channel's.
	Channel string
	// Thread is the thread's channel ID, or "" for the channel itself.
	Thread string
}

// dmGuild is the guild of direct messages.
const dmGuild = "@me"

// String encodes the thread ID as the TypeScript SDK does.
func (t ThreadID) String() string {
	s := "discord:" + t.Guild + ":" + t.Channel
	if t.Thread != "" {
		s += ":" + t.Thread
	}
	return s
}

// DecodeThreadID decodes a thread ID made by ThreadID.String. Channel and
// thread must be snowflake IDs, so that they are safe in API paths.
func DecodeThreadID(id string) (ThreadID, error) {
	parts := strings.Split(id, ":")
	if len(parts) < 3 || len(parts) > 4 || parts[0] != "discord" {
		return ThreadID{}, fmt.Errorf("discord: %q: %w", id, chat.ErrInvalidThreadID)
	}
	t := ThreadID{Guild: parts[1], Channel: parts[2]}
	if len(parts) == 4 {
		t.Thread = parts[3]
	}
	if t.Guild != dmGuild && !isSnowflake(t.Guild) || !isSnowflake(t.Channel) || t.Thread != "" && !isSnowflake(t.Thread) {
		return ThreadID{}, fmt.Errorf("discord: %q: %w", id, chat.ErrInvalidThreadID)
	}
	return t, nil
}

// snowflake matches Discord's IDs.
var snowflake = regexp.MustCompile(`^[0-9]{1,20}$`)

func isSnowflake(id string) bool { return snowflake.MatchString(id) }

// checkMessageID reports an error unless id is a snowflake, so that it is
// safe in an API path.
func checkMessageID(id string) error {
	if !isSnowflake(id) {
		return fmt.Errorf("discord: %q is not a message ID", id)
	}
	return nil
}

// isMentioned reports whether a message counts as a mention of the bot:
// the bot or one of MentionRoleIDs is mentioned, @everyone is and
// RespondToGlobalMentions is set, or a person wrote in one of
// RespondToChannelIDs.
func (a *Adapter) isMentioned(m *Message, parentChannel string) bool {
	switch {
	case slices.ContainsFunc(m.Mentions, func(u User) bool { return u.ID == a.cfg.ApplicationID }):
		return true
	case slices.ContainsFunc(m.MentionRoles, func(r string) bool { return slices.Contains(a.cfg.MentionRoleIDs, r) }):
		return true
	case a.cfg.RespondToGlobalMentions && m.MentionEveryone:
		return true
	}
	return !m.Author.Bot && slices.Contains(a.cfg.RespondToChannelIDs, parentChannel)
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("discord: adapter is not initialized")
	}
	return a.host, nil
}

// channelCache remembers which channels are threads and their parents, for
// five minutes, so events need not look each channel up.
type channelCache struct {
	now func() time.Time

	mu      sync.Mutex
	entries map[string]channelEntry
	// sweepAt is the size at which to drop expired entries.
	sweepAt int
}

type channelEntry struct {
	parent  string // "" for a channel that is not a thread
	expires time.Time
}

const (
	channelCacheTTL = 5 * time.Minute
	// minChannelSweep is the smallest cache worth sweeping.
	minChannelSweep = 10000
)

// remember records a channel's parent thread, "" for a channel that is
// not a thread.
func (c *channelCache) remember(channel, parent string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]channelEntry{}
	}
	if len(c.entries) >= max(c.sweepAt, minChannelSweep) {
		c.sweep()
		// Entries that are still fresh would be swept in vain each time.
		c.sweepAt = 2 * len(c.entries)
	}
	c.entries[channel] = channelEntry{parent: parent, expires: c.now().Add(channelCacheTTL)}
}

// parent returns a channel's cached parent and whether it was cached.
func (c *channelCache) parent(channel string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[channel]
	if !ok || c.now().After(e.expires) {
		return "", false
	}
	return e.parent, true
}

// sweep drops expired entries. The caller holds mu.
func (c *channelCache) sweep() {
	now := c.now()
	for id, e := range c.entries {
		if now.After(e.expires) {
			delete(c.entries, id)
		}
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
