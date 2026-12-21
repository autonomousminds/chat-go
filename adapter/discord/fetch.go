package discord

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// FetchMessages implements chat.Adapter: one page of a conversation's
// messages, oldest first, from the newest back (chat.Backward) or from the
// cursor on (chat.Forward). Limit defaults to 50 and is at most 100.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	target, err := a.target(ctx, t)
	if err != nil {
		return nil, err
	}
	return a.messagePage(ctx, target, threadID, opts)
}

// FetchChannelMessages implements chat.ChannelFetcher: the channel's own
// timeline, without thread replies.
func (a *Adapter) FetchChannelMessages(ctx context.Context, channelID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return nil, err
	}
	return a.messagePage(ctx, t.Channel, ThreadID{Guild: t.Guild, Channel: t.Channel}.String(), opts)
}

// messagePage lists a page of a channel's messages. Discord returns them
// newest first; the page holds them oldest first. The cursor is a message
// ID: the oldest of the page going back, the newest going forward.
func (a *Adapter) messagePage(ctx context.Context, channel, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 100)
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if opts.Cursor != "" {
		if err := checkMessageID(opts.Cursor); err != nil {
			return nil, err
		}
		if opts.Direction == chat.Forward {
			query.Set("after", opts.Cursor)
		} else {
			query.Set("before", opts.Cursor)
		}
	} else if opts.Direction == chat.Forward {
		// Without a cursor Discord returns the newest page; reading
		// forward starts at the oldest message.
		query.Set("after", "0")
	}
	var list []Message
	if err := a.call(ctx, "GET /channels/{id}/messages", http.MethodGet, "/channels/"+channel+"/messages?"+query.Encode(), nil, &list); err != nil {
		return nil, err
	}
	page := &chat.MessagePage{}
	if len(list) == limit {
		if opts.Direction == chat.Forward {
			page.NextCursor = list[0].ID
		} else {
			page.NextCursor = list[len(list)-1].ID
		}
	}
	slices.Reverse(list)
	for i := range list {
		page.Messages = append(page.Messages, a.parseMessage(&list[i], threadID))
	}
	return page, nil
}

// FetchThread implements chat.Adapter.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	c, err := a.fetchChannel(ctx, t.Channel)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   ThreadID{Guild: t.Guild, Channel: t.Channel}.String(),
		ChannelName: c.Name,
		IsDM:        c.Type == ChannelDM || c.Type == ChannelGroupDM,
		Metadata:    map[string]any{"guildId": t.Guild, "channelType": c.Type, "raw": c},
	}, nil
}

// FetchChannelInfo implements chat.ChannelFetcher.
func (a *Adapter) FetchChannelInfo(ctx context.Context, channelID string) (*chat.ChannelInfo, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return nil, err
	}
	c, err := a.fetchChannel(ctx, t.Channel)
	if err != nil {
		return nil, err
	}
	return &chat.ChannelInfo{
		ID:          channelID,
		Name:        c.Name,
		IsDM:        c.Type == ChannelDM || c.Type == ChannelGroupDM,
		MemberCount: c.MemberCount,
		Metadata:    map[string]any{"channelType": c.Type, "raw": c},
	}, nil
}

// ListThreads implements chat.ThreadLister: the channel's active threads,
// then its archived public ones, each with its first message. The cursor
// is an offset into that list. Archived threads the bot may not read are
// left out.
func (a *Adapter) ListThreads(ctx context.Context, channelID, cursor string, limit int) (*chat.ThreadPage, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return nil, err
	}
	if t.Guild == dmGuild {
		return &chat.ThreadPage{}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	offset := 0
	if cursor != "" {
		if offset, err = strconv.Atoi(cursor); err != nil || offset < 0 {
			return nil, fmt.Errorf("discord: invalid thread cursor %q", cursor)
		}
	}
	var active struct {
		Threads []Channel `json:"threads"`
	}
	if err := a.call(ctx, "GET /guilds/{id}/threads/active", http.MethodGet, "/guilds/"+t.Guild+"/threads/active", nil, &active); err != nil {
		return nil, err
	}
	var threads []Channel
	for _, th := range active.Threads {
		if th.ParentID == t.Channel {
			threads = append(threads, th)
		}
	}
	var archived struct {
		Threads []Channel `json:"threads"`
	}
	err = a.call(ctx, "GET /channels/{id}/threads/archived/public", http.MethodGet, "/channels/"+t.Channel+"/threads/archived/public?limit=100", nil, &archived)
	switch {
	case err == nil:
		for _, th := range archived.Threads {
			if !slices.ContainsFunc(threads, func(c Channel) bool { return c.ID == th.ID }) {
				threads = append(threads, th)
			}
		}
	case !isForbidden(err):
		return nil, err
	}
	page := &chat.ThreadPage{}
	if offset >= len(threads) {
		return page, nil
	}
	end := min(offset+limit, len(threads))
	if end < len(threads) {
		page.NextCursor = strconv.Itoa(end)
	}
	for _, th := range threads[offset:end] {
		summary, err := a.threadSummary(ctx, t, th)
		if err != nil {
			return nil, err
		}
		page.Threads = append(page.Threads, summary)
	}
	return page, nil
}

// threadSummary describes a thread by its first message.
func (a *Adapter) threadSummary(ctx context.Context, channel ThreadID, th Channel) (chat.ThreadSummary, error) {
	id := ThreadID{Guild: channel.Guild, Channel: channel.Channel, Thread: th.ID}.String()
	s := chat.ThreadSummary{ID: id, ReplyCount: max(th.TotalMessageSent, th.MessageCount)}
	if th.ThreadMetadata != nil {
		s.LastReplyAt, _ = time.Parse(time.RFC3339Nano, th.ThreadMetadata.ArchiveTimestamp)
	}
	var first []Message
	if err := a.call(ctx, "GET /channels/{id}/messages", http.MethodGet, "/channels/"+th.ID+"/messages?limit=1&after=0", nil, &first); err != nil {
		return s, err
	}
	if len(first) > 0 {
		s.RootMessage = a.parseMessage(&first[0], id)
	}
	return s, nil
}

// FetchUser implements chat.UserFetcher. Discord does not share users'
// email addresses with bots.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	u, err := a.fetchUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	info := &chat.UserInfo{UserID: u.ID, UserName: u.Username, FullName: u.displayName(), IsBot: u.Bot}
	if u.Avatar != "" {
		info.AvatarURL = "https://cdn.discordapp.com/avatars/" + u.ID + "/" + u.Avatar + ".png"
	}
	return info, nil
}

func (a *Adapter) fetchUser(ctx context.Context, userID string) (*User, error) {
	if !isSnowflake(userID) {
		return nil, fmt.Errorf("discord: %q is not a user ID", userID)
	}
	var u User
	if err := a.call(ctx, "GET /users/{id}", http.MethodGet, "/users/"+userID, nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

func (a *Adapter) fetchChannel(ctx context.Context, id string) (*Channel, error) {
	var c Channel
	if err := a.call(ctx, "GET /channels/{id}", http.MethodGet, "/channels/"+id, nil, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// isForbidden reports whether err is an HTTP 403 from the API.
func isForbidden(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.StatusCode == http.StatusForbidden
}
