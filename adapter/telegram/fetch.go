package telegram

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

// FetchMessages implements chat.Adapter. The Bot API cannot read history,
// so it pages through the messages this process has seen and sent; the
// Chat falls back to the history it records when there are none.
func (a *Adapter) FetchMessages(_ context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := resolveThreadID(threadID)
	if err != nil {
		return nil, err
	}
	return paginate(a.cache.thread(t.String()), opts), nil
}

// FetchChannelMessages implements chat.ChannelFetcher, from the messages
// this process has seen in every thread of the chat. A business chat is
// kept apart from the customer's own chat with the bot.
func (a *Adapter) FetchChannelMessages(_ context.Context, channelID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := resolveThreadID(channelID)
	if err != nil {
		return nil, err
	}
	return paginate(a.cache.channel(t), opts), nil
}

// FetchMessage implements chat.MessageFetcher, from the messages this
// process has seen. It returns nil when the message is not among them.
func (a *Adapter) FetchMessage(_ context.Context, threadID, msgID string) (*chat.Message, error) {
	t, err := resolveThreadID(threadID)
	if err != nil {
		return nil, err
	}
	id, err := decodeMessageID(msgID, t.ChatID)
	if err != nil {
		return nil, err
	}
	return a.cache.get(t.String(), messageID(t.ChatID, id)), nil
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
		ChannelID:   strconv.FormatInt(c.ID, 10),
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
		ID:         strconv.FormatInt(c.ID, 10),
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
