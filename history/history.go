// Package history keeps a cross-platform history of each user's messages in
// a chat.StateStore, for building a language model's context or for audit.
//
// Entries are keyed by the user key that Config.Identity of the Chat sets on
// each incoming message (chat.Message.UserKey), so one person's messages on
// Slack, Teams and WhatsApp land in one list. The Chat records nothing on
// its own: append the messages to keep, and the bot's replies with Append.
//
//	users := history.New(state, history.Config{Retention: 30 * 24 * time.Hour})
//	bot.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
//		if _, _, err := users.AppendMessage(ctx, th, m); err != nil {
//			return err
//		}
//		past, err := users.List(ctx, history.Query{UserKey: m.UserKey})
//		...
//		reply, err := th.Post(ctx, chat.Markdown(answer))
//		...
//		_, err = users.Append(ctx, th, m.UserKey, history.Input{Role: history.Assistant, Text: answer, PlatformMessageID: reply.ID})
//		return err
//	})
//
// The storage format and keys are the TypeScript SDK's ("transcripts:user:"
// lists), so the two can share a store.
package history

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// Store is a per-user message history in a state store. It is safe for
// concurrent use.
type Store struct {
	state chat.StateStore
	cfg   Config
	now   func() time.Time
}

// Config configures a Store.
type Config struct {
	// MaxPerUser is how many entries a user keeps; older ones are dropped
	// as new ones arrive. Zero means 200; a negative value means no limit.
	MaxPerUser int
	// Retention is how long a user's history is kept after their last
	// entry. Zero keeps it forever.
	Retention time.Duration
	// StoreFormatted keeps each entry's Markdown tree as well as its text.
	StoreFormatted bool
}

// Default limits.
const (
	DefaultMaxPerUser = 200
	DefaultListLimit  = 50
)

// New returns a Store that keeps its lists in state.
func New(state chat.StateStore, cfg Config) *Store {
	switch {
	case cfg.MaxPerUser == 0:
		cfg.MaxPerUser = DefaultMaxPerUser
	case cfg.MaxPerUser < 0:
		cfg.MaxPerUser = 0
	}
	return &Store{state: state, cfg: cfg, now: time.Now}
}

// Conversation is where a message was said: a *chat.Thread or a
// *chat.Channel.
type Conversation interface {
	ID() string
	Adapter() chat.Adapter
}

// AppendMessage records an incoming message as the user's. It reports false,
// and records nothing, for a message without a UserKey (the Chat's Identity
// resolver found none).
func (s *Store) AppendMessage(ctx context.Context, in Conversation, m *chat.Message) (Entry, bool, error) {
	if m.UserKey == "" {
		return Entry{}, false, nil
	}
	e, err := s.append(ctx, in, m.UserKey, Input{Role: User, Text: m.Text, Formatted: m.Formatted, PlatformMessageID: m.ID})
	return e, err == nil, err
}

// Append records a message that is not an incoming one, such as the bot's
// reply, in the history of userKey.
func (s *Store) Append(ctx context.Context, in Conversation, userKey string, input Input) (Entry, error) {
	if userKey == "" {
		return Entry{}, errors.New("history: Append needs a user key")
	}
	return s.append(ctx, in, userKey, input)
}

// List returns a user's entries that match q, oldest first.
func (s *Store) List(ctx context.Context, q Query) ([]Entry, error) {
	entries, err := s.entries(ctx, q.UserKey)
	if err != nil {
		return nil, err
	}
	entries = slices.DeleteFunc(entries, func(e Entry) bool {
		return len(q.Platforms) > 0 && !slices.Contains(q.Platforms, e.Platform) ||
			q.ThreadID != "" && e.ThreadID != q.ThreadID ||
			len(q.Roles) > 0 && !slices.Contains(q.Roles, e.Role)
	})
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	return entries, nil
}

// Count returns how many entries a user has.
func (s *Store) Count(ctx context.Context, userKey string) (int, error) {
	entries, err := s.entries(ctx, userKey)
	return len(entries), err
}

// Delete removes a user's history and returns how many entries it held.
func (s *Store) Delete(ctx context.Context, userKey string) (int, error) {
	n, err := s.Count(ctx, userKey)
	if err != nil {
		return 0, err
	}
	// State stores have no list delete, so the list is cut to a marker
	// that List skips, as in the TypeScript SDK.
	if err := s.state.AppendToList(ctx, key(userKey), json.RawMessage(tombstone), 1, s.cfg.Retention); err != nil {
		return 0, fmt.Errorf("history: deleting %s: %w", userKey, err)
	}
	return n, nil
}

func (s *Store) append(ctx context.Context, in Conversation, userKey string, input Input) (Entry, error) {
	e := Entry{
		ID:                newID(),
		UserKey:           userKey,
		Role:              input.Role,
		Text:              input.Text,
		Platform:          in.Adapter().Name(),
		PlatformMessageID: input.PlatformMessageID,
		ThreadID:          in.ID(),
		Timestamp:         s.now().Truncate(time.Millisecond),
	}
	if s.cfg.StoreFormatted {
		e.Formatted = input.Formatted
	}
	data, err := json.Marshal(e)
	if err != nil {
		return Entry{}, err
	}
	if err := s.state.AppendToList(ctx, key(userKey), data, s.cfg.MaxPerUser, s.cfg.Retention); err != nil {
		return Entry{}, fmt.Errorf("history: appending for %s: %w", userKey, err)
	}
	return e, nil
}

// entries returns a user's stored entries, without deletion markers.
func (s *Store) entries(ctx context.Context, userKey string) ([]Entry, error) {
	raw, err := s.state.List(ctx, key(userKey))
	if err != nil {
		return nil, fmt.Errorf("history: reading %s: %w", userKey, err)
	}
	entries := make([]Entry, 0, len(raw))
	for _, r := range raw {
		var marker struct {
			Tombstone bool `json:"__chatSdkTombstone"`
		}
		var e Entry
		if err := json.Unmarshal(r, &marker); err == nil && marker.Tombstone {
			continue
		}
		if err := json.Unmarshal(r, &e); err != nil {
			return nil, fmt.Errorf("history: decoding an entry of %s: %w", userKey, err)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// Role says who wrote an entry.
type Role string

// Roles.
const (
	// User is the person the history belongs to.
	User Role = "user"
	// Assistant is the bot.
	Assistant Role = "assistant"
	// System is a note the application added, such as a summary or a
	// handoff. Adapters never produce it.
	System Role = "system"
)

// Entry is one message in a user's history. Its JSON form is the TypeScript
// SDK's TranscriptEntry.
type Entry struct {
	// ID is assigned when the entry is appended.
	ID      string `json:"id"`
	UserKey string `json:"userKey"`
	Role    Role   `json:"role"`
	// Text is the message as plain text.
	Text string `json:"text"`
	// Formatted is the message's Markdown tree, when Config.StoreFormatted
	// is set.
	Formatted *markdown.Root `json:"formatted,omitempty"`
	// Platform is the adapter's name.
	Platform string `json:"platform"`
	// PlatformMessageID is the message's ID on the platform, when known.
	PlatformMessageID string `json:"platformMessageId,omitempty"`
	ThreadID          string `json:"threadId"`
	// Timestamp is when the entry was appended.
	Timestamp time.Time `json:"-"`
}

// MarshalJSON writes Timestamp in milliseconds since the epoch.
func (e Entry) MarshalJSON() ([]byte, error) {
	type plain Entry
	return json.Marshal(struct {
		plain
		Timestamp int64 `json:"timestamp"`
	}{plain(e), e.Timestamp.UnixMilli()})
}

// UnmarshalJSON reads what MarshalJSON writes.
func (e *Entry) UnmarshalJSON(data []byte) error {
	type plain Entry
	var v struct {
		plain
		Timestamp int64 `json:"timestamp"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*e = Entry(v.plain)
	e.Timestamp = time.UnixMilli(v.Timestamp)
	return nil
}

// Input is a message to append with Store.Append.
type Input struct {
	Role              Role
	Text              string
	Formatted         *markdown.Root
	PlatformMessageID string
}

// Query selects entries with Store.List.
type Query struct {
	UserKey string
	// Limit keeps the newest entries that match; zero means
	// DefaultListLimit.
	Limit int
	// Platforms, Roles and ThreadID filter the entries when set.
	Platforms []string
	Roles     []Role
	ThreadID  string
}

// PromptEntry is a message in the form language model APIs take.
type PromptEntry struct {
	Role    Role   `json:"role"`
	Content string `json:"content"`
}

// PromptEntries returns entries as prompt messages, in order, leaving out
// those without text.
func PromptEntries(entries []Entry) []PromptEntry {
	out := make([]PromptEntry, 0, len(entries))
	for _, e := range entries {
		if e.Text != "" {
			out = append(out, PromptEntry{Role: e.Role, Content: e.Text})
		}
	}
	return out
}

const tombstone = `{"__chatSdkTombstone":true}`

// key is the TypeScript SDK's key, kept from when user history was called
// transcripts.
func key(userKey string) string { return "transcripts:user:" + userKey }

func newID() string { return rand.Text() }
