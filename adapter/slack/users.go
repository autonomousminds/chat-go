package slack

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// cachedUser is a user's profile as the state store caches it, in the
// TypeScript SDK's format.
type cachedUser struct {
	AvatarURL   string `json:"avatarUrl,omitempty"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email,omitempty"`
	IsBot       bool   `json:"isBot,omitempty"`
	RealName    string `json:"realName"`
	TimeZone    string `json:"timeZone,omitempty"`
}

// FetchUser implements chat.UserFetcher.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	u, err := a.loadUser(ctx, host, userID)
	if err != nil {
		return nil, err
	}
	return &chat.UserInfo{
		UserID: userID, UserName: u.DisplayName, FullName: u.RealName,
		Email: u.Email, AvatarURL: u.AvatarURL, IsBot: u.IsBot, TimeZone: u.TimeZone,
	}, nil
}

// lookupUser returns a user's profile, from the cache or from Slack, or nil
// when Slack cannot say. Names are cosmetic, so a failed lookup is logged
// and the caller falls back to the user ID.
func (a *Adapter) lookupUser(ctx context.Context, host chat.Services, userID string) *cachedUser {
	if userID == "" {
		return nil
	}
	u, err := a.loadUser(ctx, host, userID)
	if err != nil {
		host.Logger().WarnContext(ctx, "slack: looking up user", "user", userID, "error", err)
		return nil
	}
	return u
}

func (a *Adapter) loadUser(ctx context.Context, host chat.Services, userID string) (*cachedUser, error) {
	key := userKey(ctx, userID)
	if raw, err := host.State().Get(ctx, key); err != nil {
		return nil, err
	} else if raw != nil {
		var u cachedUser
		if json.Unmarshal(raw, &u) == nil {
			return &u, nil
		}
	}
	var resp struct {
		Response
		User struct {
			IsBot    bool   `json:"is_bot"`
			Name     string `json:"name"`
			RealName string `json:"real_name"`
			TZ       string `json:"tz"`
			Profile  struct {
				DisplayName string `json:"display_name"`
				RealName    string `json:"real_name"`
				Email       string `json:"email"`
				Image192    string `json:"image_192"`
			} `json:"profile"`
		} `json:"user"`
	}
	if err := a.client.Call(ctx, "users.info", Args{"user": userID}, &resp); err != nil {
		return nil, err
	}
	p := resp.User
	display := cmp.Or(p.Profile.DisplayName, p.Profile.RealName, p.RealName, p.Name, userID)
	u := &cachedUser{
		AvatarURL:   p.Profile.Image192,
		DisplayName: display,
		Email:       p.Profile.Email,
		IsBot:       p.IsBot,
		RealName:    cmp.Or(p.RealName, p.Profile.RealName, display),
		TimeZone:    p.TZ,
	}
	raw, _ := json.Marshal(u) // strings and a bool always encode
	if err := host.State().Set(ctx, key, raw, userCacheTTL); err != nil {
		return nil, err
	}
	// Index users by name, so outgoing @name mentions can be resolved.
	byName := "slack:user-by-name:" + cacheScope(ctx) + strings.ToLower(display)
	ids, err := host.State().List(ctx, byName)
	if err != nil {
		return nil, err
	}
	id, _ := json.Marshal(userID)
	for _, existing := range ids {
		if string(existing) == string(id) {
			return u, nil
		}
	}
	if err := host.State().AppendToList(ctx, byName, id, 50, userCacheTTL); err != nil {
		return nil, err
	}
	return u, nil
}

// userChanged forgets the cached profile of a user who changed it.
func (a *Adapter) userChanged(ctx context.Context, host chat.Services, raw json.RawMessage) error {
	var ev struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return fmt.Errorf("slack: decoding user_change: %w", err)
	}
	return host.State().Delete(ctx, userKey(ctx, ev.User.ID))
}

// userKey is the state key of a user's cached profile.
func userKey(ctx context.Context, userID string) string {
	return "slack:user:" + cacheScope(ctx) + userID
}

// mentionNamer returns a function that labels each bare user mention in
// mrkdwn text with the user's display name, <@U123> becoming <@U123|alice>,
// so the message reads "@alice" rather than "@U123". A user whose name can't
// be found keeps the ID.
func (a *Adapter) mentionNamer(ctx context.Context, host chat.Services) func(text string) string {
	names := map[string]string{}
	return func(text string) string {
		return bareUserMention.ReplaceAllStringFunc(text, func(m string) string {
			id := strings.TrimSuffix(m[2:len(m)-1], "|")
			name, ok := names[id]
			if !ok {
				if u := a.lookupUser(ctx, host, id); u != nil {
					name = angleEscaper.Replace(u.DisplayName)
				}
				names[id] = name
			}
			if name == "" {
				return m
			}
			return "<@" + id + "|" + name + ">"
		})
	}
}

// angleEscaper escapes what would end a token early. An & may already be part
// of an escape.
var angleEscaper = strings.NewReplacer("<", "&lt;", ">", "&gt;")

// bareUserMention matches a user mention without a label, such as <@U123>.
var bareUserMention = regexp.MustCompile(`<@[UW][A-Z0-9]+\|?>`)

// cacheScope separates cached data of different workspaces of one app:
// by installation for events and ForWorkspace, by a hash of the token for a
// bare WithToken, and not at all for an app with one BotToken.
func cacheScope(ctx context.Context) string {
	if w, ok := workspaceFrom(ctx); ok && w.installationID != "" {
		return w.installationID + ":"
	}
	if token, ok := TokenFrom(ctx); ok {
		sum := sha256.Sum256([]byte(token))
		return "token-" + hex.EncodeToString(sum[:8]) + ":"
	}
	return ""
}

const userCacheTTL = 8 * 24 * time.Hour
