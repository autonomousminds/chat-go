package gchat

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// FetchUser implements chat.UserFetcher from the users the adapter has
// seen: Google Chat has no API to look a user up. It returns nil and no
// error for a user it has not seen.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	if a.users == nil {
		return nil, nil
	}
	u, err := a.users.get(ctx, userID)
	if err != nil || u == nil {
		return nil, err
	}
	return &chat.UserInfo{
		UserID:    userID,
		UserName:  u.DisplayName,
		FullName:  u.DisplayName,
		Email:     u.Email,
		AvatarURL: u.AvatarURL,
		IsBot:     u.IsBot != nil && *u.IsBot,
	}, nil
}

// userCache remembers users' names and emails from webhook messages, which
// carry them, for Pub/Sub and fetched messages, which do not. Entries live
// in the state store, shared by every instance, and in memory.
type userCache struct {
	state chat.ValueStore

	mu     sync.Mutex
	memory map[string]cachedUser
}

// cachedUser is a user as the state store keeps it, in the TypeScript
// SDK's format.
type cachedUser struct {
	AvatarURL   string `json:"avatarUrl,omitempty"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email,omitempty"`
	IsBot       *bool  `json:"isBot,omitempty"`
}

const userCacheTTL = 7 * 24 * time.Hour

func newUserCache(state chat.ValueStore) *userCache {
	return &userCache{state: state, memory: map[string]cachedUser{}}
}

func userKey(id string) string { return "gchat:user:" + id }

// set records a user seen on a webhook. Fields u lacks keep their cached
// values.
func (c *userCache) set(ctx context.Context, u *User) error {
	if u == nil || u.Name == "" || u.DisplayName == "" || u.DisplayName == "unknown" {
		return nil
	}
	existing, err := c.get(ctx, u.Name)
	if err != nil {
		return err
	}
	isBot := u.Type == "BOT"
	entry := cachedUser{DisplayName: u.DisplayName, Email: u.Email, AvatarURL: u.AvatarURL, IsBot: &isBot}
	if existing != nil {
		entry.Email = firstNonEmpty(entry.Email, existing.Email)
		entry.AvatarURL = firstNonEmpty(entry.AvatarURL, existing.AvatarURL)
	}
	entry = c.remember(u.Name, entry)
	raw, _ := json.Marshal(entry) // strings and a bool always encode
	return c.state.Set(ctx, userKey(u.Name), raw, userCacheTTL)
}

// get returns a cached user, or nil. An entry in memory with an email is
// complete; one without may be behind the state store, where another
// instance may have stored the email since.
func (c *userCache) get(ctx context.Context, id string) (*cachedUser, error) {
	if id == "" || id == "unknown" {
		return nil, nil
	}
	c.mu.Lock()
	inMemory, ok := c.memory[id]
	c.mu.Unlock()
	if ok && inMemory.Email != "" {
		return &inMemory, nil
	}
	raw, err := c.state.Get(ctx, userKey(id))
	if err != nil {
		return nil, err
	}
	var stored cachedUser
	if raw == nil || json.Unmarshal(raw, &stored) != nil {
		if ok {
			return &inMemory, nil
		}
		return nil, nil
	}
	if ok {
		stored.DisplayName = firstNonEmpty(inMemory.DisplayName, stored.DisplayName)
		stored.Email = firstNonEmpty(inMemory.Email, stored.Email)
		stored.AvatarURL = firstNonEmpty(inMemory.AvatarURL, stored.AvatarURL)
		if inMemory.IsBot != nil {
			stored.IsBot = inMemory.IsBot
		}
	}
	c.remember(id, stored)
	return &stored, nil
}

// resolve returns a user's display name and email for a message that may
// lack them: the name given, the bot's name for the bot, a cached name, or
// "User {id}". The email comes from the cache only. A name given is
// remembered, without replacing an entry written from a webhook.
func (c *userCache) resolve(ctx context.Context, id, given, botUserID, botName string) (name, email string, err error) {
	isSelf := botUserID != "" && id == botUserID
	var cached *cachedUser
	if !isSelf {
		if cached, err = c.get(ctx, id); err != nil {
			return "", "", err
		}
	}
	if cached != nil {
		email = cached.Email
	}
	switch {
	case given != "" && given != "unknown":
		return given, email, c.rememberName(ctx, id, given, cached)
	case isSelf:
		return botName, email, nil
	case cached != nil && cached.DisplayName != "":
		return cached.DisplayName, email, nil
	}
	return strings.Replace(id, "users/", "User ", 1), email, nil
}

func (c *userCache) rememberName(ctx context.Context, id, name string, cached *cachedUser) error {
	if id == "" || id == "unknown" {
		return nil
	}
	entry := cachedUser{DisplayName: name}
	if cached != nil {
		entry = *cached
		entry.DisplayName = name
	}
	entry = c.remember(id, entry)
	raw, _ := json.Marshal(entry)
	_, err := c.state.SetIfNotExists(ctx, userKey(id), raw, userCacheTTL)
	return err
}

// remember keeps a user in memory, which starts over when it is full. It
// fills in what u lacks and another call stored since u was looked up, and
// returns the result.
func (c *userCache) remember(id string, u cachedUser) cachedUser {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.memory) >= maxUsersInMemory {
		clear(c.memory)
	}
	known := c.memory[id]
	u.Email = firstNonEmpty(u.Email, known.Email)
	u.AvatarURL = firstNonEmpty(u.AvatarURL, known.AvatarURL)
	if u.IsBot == nil {
		u.IsBot = known.IsBot
	}
	c.memory[id] = u
	return u
}

// maxUsersInMemory caps the users kept in memory.
const maxUsersInMemory = 10_000
