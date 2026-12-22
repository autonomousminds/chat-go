package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

// FetchMessages implements chat.Adapter. Messages come oldest first. Going
// backward (the default), the cursor is the oldest message's timestamp and
// the page holds the newest messages before it; going forward, the cursor is
// Slack's own.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.ThreadTS == "" {
		// A whole DM conversation: its history is the channel's.
		return a.history(ctx, t.Channel, opts, func(*event) string { return threadID })
	}
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	var replies []*event
	var next string
	if opts.Direction == chat.Forward {
		replies, next, err = a.repliesAfter(ctx, t, pageLimit(opts.Limit), opts.Cursor)
	} else {
		replies, next, err = a.repliesBefore(ctx, t, pageLimit(opts.Limit), opts.Cursor)
	}
	if err != nil {
		return nil, err
	}
	return a.page(ctx, host, replies, func(*event) string { return threadID }, next)
}

// repliesAfter returns the page of a thread's messages at Slack's cursor, and
// the cursor of the next page.
func (a *Adapter) repliesAfter(ctx context.Context, t ThreadID, limit int, cursor string) ([]*event, string, error) {
	var resp historyResponse
	if err := a.client.Call(ctx, "conversations.replies", Args{"channel": t.Channel, "ts": t.ThreadTS, "limit": limit, "cursor": nilIfEmptyString(cursor)}, &resp); err != nil {
		return nil, "", err
	}
	msgs := resp.Messages
	if cursor != "" {
		// Slack repeats the parent at the top of every page.
		msgs = slices.DeleteFunc(msgs, func(m *event) bool { return m.TS == t.ThreadTS })
	}
	return msgs, resp.ResponseMetadata.NextCursor, nil
}

// repliesBefore returns the newest limit messages of a thread before the
// timestamp latest, or its newest when that is empty, and the timestamp to
// continue before.
func (a *Adapter) repliesBefore(ctx context.Context, t ThreadID, limit int, latest string) ([]*event, string, error) {
	// Slack pages replies oldest first, so collect them all, keeping the
	// newest limit+1.
	var kept []*event
	args := Args{"channel": t.Channel, "ts": t.ThreadTS, "limit": 1000, "inclusive": false}
	if latest != "" {
		args["latest"] = latest
	}
	parentSeen := false
	for {
		var resp historyResponse
		if err := a.client.Call(ctx, "conversations.replies", args, &resp); err != nil {
			return nil, "", err
		}
		for _, m := range resp.Messages {
			if m.TS == t.ThreadTS {
				// The parent is at the top of these pages too.
				if parentSeen {
					continue
				}
				parentSeen = true
			}
			if latest == "" || m.TS < latest {
				kept = append(kept, m)
			}
		}
		if len(kept) > limit+1 {
			kept = kept[len(kept)-limit-1:]
		}
		cursor := resp.ResponseMetadata.NextCursor
		if cursor == "" {
			break
		}
		args["cursor"] = cursor
	}
	if len(kept) <= limit {
		return kept, "", nil
	}
	kept = kept[len(kept)-limit:]
	return kept, kept[0].TS, nil
}

// FetchMessage implements chat.MessageFetcher. It returns nil when the
// message is not in the thread or is gone.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	var resp historyResponse
	ts := cmp.Or(t.ThreadTS, messageID)
	// The thread's parent comes along with a reply.
	if err := a.client.Call(ctx, "conversations.replies", Args{"channel": t.Channel, "ts": ts, "oldest": messageID, "inclusive": true, "limit": 2}, &resp); err != nil {
		if platformCode(err) == "thread_not_found" {
			return nil, nil
		}
		return nil, err
	}
	for _, m := range resp.Messages {
		if m.Subtype == "tombstone" {
			continue // stands in for a deleted message that has replies
		}
		if m.TS == messageID {
			m.Channel = t.Channel
			return a.parseMessage(ctx, host, m, threadID)
		}
	}
	return nil, nil
}

// FetchThread implements chat.Adapter.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	info, raw, err := a.conversationInfo(ctx, t.Channel)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID: threadID, ChannelID: "slack:" + t.Channel, ChannelName: info.Name,
		Visibility: info.visibility(t.Channel), IsDM: info.IsIM || strings.HasPrefix(t.Channel, "D"),
		Metadata: map[string]any{"threadTs": t.ThreadTS, "channel": raw},
	}, nil
}

// FetchChannelInfo implements chat.ChannelFetcher.
func (a *Adapter) FetchChannelInfo(ctx context.Context, channelID string) (*chat.ChannelInfo, error) {
	channel, err := channelOf(channelID)
	if err != nil {
		return nil, err
	}
	info, raw, err := a.conversationInfo(ctx, channel)
	if err != nil {
		return nil, err
	}
	return &chat.ChannelInfo{
		ID: channelID, Name: info.Name, Visibility: info.visibility(channel),
		IsDM: info.IsIM || info.IsMPIM, MemberCount: info.NumMembers,
		Metadata: map[string]any{"purpose": info.Purpose.Value, "topic": info.Topic.Value, "channel": raw},
	}, nil
}

// FetchChannelMessages implements chat.ChannelFetcher with the channel's
// top-level messages, oldest first. The cursor is a message timestamp.
func (a *Adapter) FetchChannelMessages(ctx context.Context, channelID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	channel, err := channelOf(channelID)
	if err != nil {
		return nil, err
	}
	return a.history(ctx, channel, opts, func(m *event) string {
		// A reply that was also sent to the conversation stays in its thread.
		if strings.HasPrefix(channel, "D") && !a.cfg.AgentView && cmp.Or(m.ThreadTS, m.TS) == m.TS {
			return ThreadID{Channel: channel}.String()
		}
		return ThreadID{Channel: channel, ThreadTS: cmp.Or(m.ThreadTS, m.TS)}.String()
	})
}

// history fetches a page of a channel's top-level messages, oldest first.
func (a *Adapter) history(ctx context.Context, channel string, opts chat.FetchOptions, threadIDOf func(*event) string) (*chat.MessagePage, error) {
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	limit := pageLimit(opts.Limit)
	if opts.Direction == chat.Forward {
		msgs, next, err := a.historyAfter(ctx, channel, opts.Cursor, limit)
		if err != nil {
			return nil, err
		}
		return a.page(ctx, host, msgs, threadIDOf, next)
	}
	args := Args{"channel": channel, "limit": limit, "latest": nilIfEmptyString(opts.Cursor), "inclusive": false}
	var resp historyResponse
	if err := a.client.Call(ctx, "conversations.history", args, &resp); err != nil {
		return nil, err
	}
	msgs := slices.Clone(resp.Messages)
	slices.Reverse(msgs) // Slack sends newest first
	next := ""
	if resp.more() && len(msgs) > 0 {
		next = msgs[0].TS
	}
	return a.page(ctx, host, msgs, threadIDOf, next)
}

// historyAfter returns the first limit top-level messages of a channel after
// the timestamp after, oldest first, and the timestamp to go on from, or "" at
// the end.
//
// Slack's documentation says that the newest messages of a time range come
// first, and used to say that with only a start they are the ones closest to
// it. So this asks for what lies before each page until nothing does, which
// under the older rule is one call more and under the newer one reads the
// channel back to after.
func (a *Adapter) historyAfter(ctx context.Context, channel, after string, limit int) (msgs []*event, next string, err error) {
	// Without a start, begin before any message.
	args := Args{"channel": channel, "limit": limit, "oldest": cmp.Or(after, "1"), "inclusive": false}
	more := false
	for {
		var resp historyResponse
		if err := a.client.Call(ctx, "conversations.history", args, &resp); err != nil {
			return nil, "", err
		}
		page := slices.Clone(resp.Messages)
		slices.Reverse(page) // Slack sends newest first
		if len(page) > 0 {
			msgs = append(page, msgs...)
			args["latest"], args["limit"] = page[0].TS, historyLimitMax
		}
		more = more || resp.more()
		if len(msgs) > limit {
			msgs, more = msgs[:limit], true
		}
		if len(page) == 0 || !resp.more() {
			break
		}
	}
	if more && len(msgs) > 0 {
		next = msgs[len(msgs)-1].TS
	}
	return msgs, next, nil
}

// ListThreads implements chat.ThreadLister with the channel's messages
// that have replies, newest first. The cursor is a message timestamp.
func (a *Adapter) ListThreads(ctx context.Context, channelID, cursor string, limit int) (*chat.ThreadPage, error) {
	channel, err := channelOf(channelID)
	if err != nil {
		return nil, err
	}
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	var resp historyResponse
	// Not every message has replies, so ask for more than needed.
	args := Args{"channel": channel, "limit": min(limit*3, 200), "latest": nilIfEmptyString(cursor), "inclusive": false}
	if err := a.client.Call(ctx, "conversations.history", args, &resp); err != nil {
		return nil, err
	}
	page := &chat.ThreadPage{}
	if n := len(resp.Messages); n > 0 && resp.more() {
		page.NextCursor = resp.Messages[n-1].TS
	}
	for i, m := range resp.Messages {
		if m.ReplyCount == 0 {
			continue
		}
		if len(page.Threads) == limit {
			// The next page starts at this message.
			page.NextCursor = resp.Messages[i-1].TS
			break
		}
		m.Channel = channel
		threadID := ThreadID{Channel: channel, ThreadTS: m.TS}.String()
		root, err := a.parseMessage(ctx, host, m, threadID)
		if err != nil {
			return nil, err
		}
		page.Threads = append(page.Threads, chat.ThreadSummary{
			ID: threadID, RootMessage: root, ReplyCount: m.ReplyCount, LastReplyAt: parseTS(m.LatestReply),
		})
	}
	return page, nil
}

// page parses fetched messages into a page.
func (a *Adapter) page(ctx context.Context, host chat.Host, msgs []*event, threadIDOf func(*event) string, next string) (*chat.MessagePage, error) {
	page := &chat.MessagePage{NextCursor: next, Messages: make([]*chat.Message, 0, len(msgs))}
	for _, m := range msgs {
		if m.Subtype == "tombstone" {
			continue // stands in for a deleted message that has replies
		}
		parsed, err := a.parseMessage(ctx, host, m, threadIDOf(m))
		if err != nil {
			return nil, err
		}
		page.Messages = append(page.Messages, parsed)
	}
	return page, nil
}

type historyResponse struct {
	Response
	Messages []*event `json:"messages"`
	HasMore  bool     `json:"has_more"`
}

// more reports whether Slack has another page.
func (r *historyResponse) more() bool { return r.HasMore || r.ResponseMetadata.NextCursor != "" }

type conversation struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	IsIM        bool   `json:"is_im"`
	IsMPIM      bool   `json:"is_mpim"`
	IsPrivate   bool   `json:"is_private"`
	IsExtShared bool   `json:"is_ext_shared"`
	NumMembers  int    `json:"num_members"`
	Purpose     struct {
		Value string `json:"value"`
	} `json:"purpose"`
	Topic struct {
		Value string `json:"value"`
	} `json:"topic"`
}

func (c *conversation) visibility(channel string) chat.ChannelVisibility {
	switch {
	case c.IsExtShared:
		return chat.VisibilityExternal
	case c.IsPrivate, c.IsIM, c.IsMPIM, strings.HasPrefix(channel, "D"), strings.HasPrefix(channel, "G"):
		return chat.VisibilityPrivate
	case strings.HasPrefix(channel, "C"):
		return chat.VisibilityWorkspace
	}
	return chat.VisibilityUnknown
}

func (a *Adapter) conversationInfo(ctx context.Context, channel string) (*conversation, json.RawMessage, error) {
	var resp struct {
		Response
		Channel json.RawMessage `json:"channel"`
	}
	if err := a.client.Call(ctx, "conversations.info", Args{"channel": channel}, &resp); err != nil {
		return nil, nil, err
	}
	var c conversation
	if err := json.Unmarshal(resp.Channel, &c); err != nil {
		return nil, nil, fmt.Errorf("slack: decoding channel %s: %w", channel, err)
	}
	return &c, resp.Channel, nil
}

// channelOf returns the Slack channel of a chat channel ID, "slack:C123".
func channelOf(channelID string) (string, error) {
	parts := strings.Split(channelID, ":")
	if len(parts) < 2 || parts[0] != "slack" || parts[1] == "" {
		return "", fmt.Errorf("slack: channel %q: %w", channelID, chat.ErrInvalidThreadID)
	}
	return parts[1], nil
}

// pageLimit is the number of messages to ask Slack for, when the caller wants
// n and zero means the default.
func pageLimit(n int) int {
	if n <= 0 {
		return 100
	}
	return min(n, historyLimitMax)
}

// historyLimitMax is the most messages Slack returns in a page.
const historyLimitMax = 999

// nilIfEmptyString turns "" into nil, which Args leaves out.
func nilIfEmptyString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
