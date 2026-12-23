package telegram

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/recorded"
)

// FetchMessages implements chat.Adapter. The Bot API cannot read history,
// so it pages through the messages this process has seen and sent and, unless
// Config.DisableThreadHistory is set, those the Chat has recorded.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := resolveThreadID(threadID)
	if err != nil {
		return nil, err
	}
	msgs, err := a.known(ctx, t)
	if err != nil {
		return nil, err
	}
	return paginate(msgs, opts), nil
}

// FetchChannelMessages implements chat.ChannelFetcher, from the messages
// this process has seen in every thread of the chat and those the Chat has
// recorded. A business chat is kept apart from the customer's own chat with
// the bot.
func (a *Adapter) FetchChannelMessages(ctx context.Context, channelID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := resolveThreadID(channelID)
	if err != nil {
		return nil, err
	}
	t.TopicID = 0
	msgs, err := a.withRecorded(ctx, t, a.cache.channel(t), nil)
	if err != nil {
		return nil, err
	}
	return paginate(msgs, opts), nil
}

// FetchMessage implements chat.MessageFetcher, from the messages this
// process has seen and those the Chat has recorded. It returns nil when the
// message is not among them.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, msgID string) (*chat.Message, error) {
	t, err := resolveThreadID(threadID)
	if err != nil {
		return nil, err
	}
	id, err := decodeMessageID(msgID, t.ChatID)
	if err != nil {
		return nil, err
	}
	msgID = messageID(t.ChatID, id)
	if m := a.cache.get(t.String(), msgID); m != nil {
		if host := a.hostOrNil(); host != nil && !a.cfg.DisableThreadHistory {
			if gone, err := recorded.Deleted(ctx, host.State(), m.ThreadID, msgID); err != nil || gone {
				return nil, err
			}
		}
		return m, nil
	}
	msgs, err := a.known(ctx, t)
	if i := slices.IndexFunc(msgs, func(m *chat.Message) bool { return m.ID == msgID }); i >= 0 {
		return msgs[i], nil
	}
	return nil, err
}

// FetchThread implements chat.Adapter.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := resolveThreadID(threadID)
	if err != nil {
		return nil, err
	}
	var c Chat
	err = a.call(ctx, "getChat", map[string]any{"chat_id": t.ChatID}, &c)
	if t.BusinessConnectionID != "" {
		// getChat knows only chats the bot itself is in, which may not
		// include a business customer's; use a message's chat instead.
		if err != nil {
			cached := a.cache.latest(t.String())
			raw, ok := (*Message)(nil), false
			if cached != nil {
				raw, ok = cached.Raw.(*Message)
			}
			if !ok {
				return nil, err
			}
			c = raw.Chat
		}
		return &chat.ThreadInfo{
			ID:          t.String(),
			ChannelID:   t.String(),
			ChannelName: chatName(&c),
			Visibility:  chat.VisibilityPrivate,
			IsDM:        true,
			Metadata:    map[string]any{"chat": c, "businessConnectionId": t.BusinessConnectionID},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	meta := map[string]any{"chat": c}
	if t.TopicID != 0 {
		meta["messageThreadId"] = t.TopicID
	}
	return &chat.ThreadInfo{
		ID:          t.String(),
		ChannelID:   ThreadID{ChatID: strconv.FormatInt(c.ID, 10)}.String(),
		ChannelName: chatName(&c),
		Visibility:  visibility(&c),
		IsDM:        c.Type == ChatPrivate,
		Metadata:    meta,
	}, nil
}

// FetchChannelInfo implements chat.ChannelFetcher. MemberCount is zero
// when Telegram does not tell the bot.
func (a *Adapter) FetchChannelInfo(ctx context.Context, channelID string) (*chat.ChannelInfo, error) {
	t, err := resolveThreadID(channelID)
	if err != nil {
		return nil, err
	}
	var c Chat
	if err := a.call(ctx, "getChat", map[string]any{"chat_id": t.ChatID}, &c); err != nil {
		return nil, err
	}
	info := &chat.ChannelInfo{
		ID:         ThreadID{ChatID: strconv.FormatInt(c.ID, 10), BusinessConnectionID: t.BusinessConnectionID}.String(),
		Name:       chatName(&c),
		Visibility: visibility(&c),
		IsDM:       c.Type == ChatPrivate,
		Metadata:   map[string]any{"chat": c},
	}
	// Some chats do not let bots count their members; that is not an error.
	var count int
	if a.call(ctx, "getChatMemberCount", map[string]any{"chat_id": t.ChatID}, &count) == nil {
		info.MemberCount = count
	}
	return info, nil
}

// known returns the messages of a thread that this process has seen or the
// Chat has recorded, oldest first.
func (a *Adapter) known(ctx context.Context, t ThreadID) ([]*chat.Message, error) {
	return a.withRecorded(ctx, t, a.cache.thread(t.String()), func(m *chat.Message) bool {
		// The record of a chat also has the messages of its topics.
		return m.ThreadID == t.String()
	})
}

// withRecorded adds to the messages seen of a conversation those that only
// the Chat's record of it has, oldest first. keep is as for recorded.Merge.
func (a *Adapter) withRecorded(ctx context.Context, t ThreadID, seen []*chat.Message, keep func(*chat.Message) bool) ([]*chat.Message, error) {
	host := a.hostOrNil()
	if host == nil || a.cfg.DisableThreadHistory {
		return seen, nil
	}
	msgs, err := recorded.Merge(ctx, host.State(), a, t.String(), seen, keep)
	if err != nil {
		return nil, err
	}
	// The Chat records the time of a post by its own clock, so the order is
	// that of the message numbers.
	slices.SortStableFunc(msgs, func(x, y *chat.Message) int { return cmp.Compare(sequence(x.ID), sequence(y.ID)) })
	return msgs, nil
}

func visibility(c *Chat) chat.ChannelVisibility {
	if c.Type == ChatPrivate {
		return chat.VisibilityPrivate
	}
	return chat.VisibilityUnknown
}

// FetchUser implements chat.UserFetcher with getChat, which knows users who
// have talked to the bot. It returns nil for others, groups and channels. Telegram
// does not say there whether the user is a bot.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	var c Chat
	if err := a.call(ctx, "getChat", map[string]any{"chat_id": userID}, &c); err != nil {
		if e, ok := errors.AsType[*APIError](err); ok && strings.Contains(strings.ToLower(e.Description), "chat not found") {
			return nil, nil
		}
		return nil, err
	}
	if c.Type != ChatPrivate {
		return nil, nil
	}
	id := strconv.FormatInt(c.ID, 10)
	return &chat.UserInfo{
		UserID:   id,
		UserName: cmp.Or(c.Username, c.FirstName, id),
		FullName: cmp.Or(chatName(&c), id),
	}, nil
}
