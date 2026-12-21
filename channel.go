package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"time"
)

// A Channel holds threads: a Slack channel, a Teams channel, a Discord
// channel. On platforms where a channel is a single conversation, such as
// WhatsApp, posting to it posts in the conversation.
type Channel struct {
	chat    *Chat
	adapter Adapter
	id      string
	isDM    bool
}

func (c *Chat) newChannel(a Adapter, channelID string) *Channel {
	return &Channel{chat: c, adapter: a, id: channelID, isDM: c.isDM(a, channelID)}
}

// ID returns the channel's ID.
func (ch *Channel) ID() string { return ch.id }

// Adapter returns the channel's adapter.
func (ch *Channel) Adapter() Adapter { return ch.adapter }

// IsDM reports whether the channel is a direct conversation.
func (ch *Channel) IsDM() bool { return ch.isDM }

// Thread returns the thread with the given ID in this channel.
func (ch *Channel) Thread(threadID string) *Thread {
	return ch.chat.newThread(ch.chat.ctx, ch.adapter, threadID, nil)
}

// Post posts m at the top level of the channel, starting a new thread on
// threaded platforms.
func (ch *Channel) Post(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	return traced(ctx, ch.chat, "chat.channel.post", ch.adapter, func(ctx context.Context) (*PostedMessage, error) {
		return ch.post(ctx, m)
	})
}

func (ch *Channel) post(ctx context.Context, m PostableMessage) (*PostedMessage, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	var sent *SentMessage
	var err error
	if p, ok := ch.adapter.(ChannelPoster); ok {
		sent, err = p.PostChannelMessage(ctx, ch.id, m)
	} else {
		sent, err = ch.adapter.PostMessage(ctx, ch.id, m)
	}
	if err != nil {
		return nil, err
	}
	return ch.asThread().posted(ctx, sent, m, nil)
}

// PostEphemeral posts m so that only the user sees it; see
// Thread.PostEphemeral.
func (ch *Channel) PostEphemeral(ctx context.Context, userID string, m PostableMessage, fallbackToDM bool) (*SentMessage, bool, error) {
	return ch.asThread().PostEphemeral(ctx, userID, m, fallbackToDM)
}

// Schedule delivers m to the channel at the given time.
func (ch *Channel) Schedule(ctx context.Context, m PostableMessage, at time.Time) (*ScheduledMessage, error) {
	return ch.asThread().Schedule(ctx, m, at)
}

// StartTyping shows a typing indicator in the channel.
func (ch *Channel) StartTyping(ctx context.Context, status string) error {
	return ch.adapter.StartTyping(ctx, ch.id, TypingOptions{Status: status})
}

// MentionUser returns the markup that @-mentions a user.
func (ch *Channel) MentionUser(userID string) string { return ch.asThread().MentionUser(userID) }

// State decodes the channel's state into dst and reports whether there was
// any.
func (ch *Channel) State(ctx context.Context, dst any) (bool, error) {
	return getState(ctx, ch.chat.state, channelStateKey(ch.id), dst)
}

// SetState replaces the channel's state with v.
func (ch *Channel) SetState(ctx context.Context, v any) error {
	return setState(ctx, ch.chat.state, channelStateKey(ch.id), v)
}

// MergeState sets the given top-level fields of the channel's state.
func (ch *Channel) MergeState(ctx context.Context, fields map[string]any) error {
	return mergeState(ctx, ch.chat.state, channelStateKey(ch.id), fields)
}

// Info fetches the channel's details. Adapters that cannot describe channels
// return what the ID alone says.
func (ch *Channel) Info(ctx context.Context) (*ChannelInfo, error) {
	if f, ok := ch.adapter.(ChannelFetcher); ok {
		return f.FetchChannelInfo(ctx, ch.id)
	}
	return &ChannelInfo{ID: ch.id, IsDM: ch.isDM, Visibility: VisibilityUnknown}, nil
}

// FetchMessages returns one page of the channel's top-level messages,
// oldest first within the page; see Thread.FetchMessages.
func (ch *Channel) FetchMessages(ctx context.Context, opts FetchOptions) (*MessagePage, error) {
	var page *MessagePage
	var err error
	if f, ok := ch.adapter.(ChannelFetcher); ok {
		page, err = f.FetchChannelMessages(ctx, ch.id, opts)
	} else {
		page, err = ch.adapter.FetchMessages(ctx, ch.id, opts)
	}
	if err != nil {
		return nil, err
	}
	return ch.chat.historyPage(ctx, ch.adapter, ch.id, page, opts)
}

// ListThreads returns one page of the channel's threads, most recently
// active first; limit zero means the adapter's default. It returns an error
// wrapping ErrNotSupported on platforms that cannot list threads.
func (ch *Channel) ListThreads(ctx context.Context, cursor string, limit int) (*ThreadPage, error) {
	l, ok := ch.adapter.(ThreadLister)
	if !ok {
		return nil, NotSupported(ch.adapter.Name(), "listing threads")
	}
	return l.ListThreads(ctx, ch.id, cursor, limit)
}

// Messages iterates over the channel's top-level messages, newest first.
func (ch *Channel) Messages(ctx context.Context) iter.Seq2[*Message, error] {
	return func(yield func(*Message, error) bool) {
		cursor, any := "", false
		for {
			opts := FetchOptions{Cursor: cursor, Direction: Backward}
			var page *MessagePage
			var err error
			if f, ok := ch.adapter.(ChannelFetcher); ok {
				page, err = f.FetchChannelMessages(ctx, ch.id, opts)
			} else {
				page, err = ch.adapter.FetchMessages(ctx, ch.id, opts)
			}
			if err != nil {
				yield(nil, err)
				return
			}
			for i := len(page.Messages) - 1; i >= 0; i-- {
				any = true
				if !yield(page.Messages[i], nil) {
					return
				}
			}
			if len(page.Messages) == 0 || page.NextCursor == "" || page.NextCursor == cursor {
				break
			}
			cursor = page.NextCursor
		}
		if any || !ch.chat.traits(ch.adapter).PersistThreadHistory {
			return
		}
		cached, err := ch.chat.storedHistory(ctx, ch.adapter, ch.id, 0)
		if err != nil {
			yield(nil, err)
			return
		}
		for i := len(cached) - 1; i >= 0; i-- {
			if !yield(cached[i], nil) {
				return
			}
		}
	}
}

// Threads iterates over the channel's threads, most recently active first.
// It yields nothing on platforms without threads.
func (ch *Channel) Threads(ctx context.Context) iter.Seq2[ThreadSummary, error] {
	return func(yield func(ThreadSummary, error) bool) {
		l, ok := ch.adapter.(ThreadLister)
		if !ok {
			return
		}
		cursor := ""
		for {
			page, err := l.ListThreads(ctx, ch.id, cursor, 0)
			if err != nil {
				yield(ThreadSummary{}, err)
				return
			}
			for _, t := range page.Threads {
				if !yield(t, nil) {
					return
				}
			}
			if len(page.Threads) == 0 || page.NextCursor == "" || page.NextCursor == cursor {
				return
			}
			cursor = page.NextCursor
		}
	}
}

// MarshalJSON encodes the channel in the TypeScript SDK's SerializedChannel
// format.
func (ch *Channel) MarshalJSON() ([]byte, error) {
	return json.Marshal(serializedChannel{Type: "chat:Channel", Adapter: ch.adapter.Name(), ID: ch.id, IsDM: ch.isDM})
}

// ChannelFromJSON restores a channel encoded by Channel.MarshalJSON.
func (c *Chat) ChannelFromJSON(data []byte) (*Channel, error) {
	var s serializedChannel
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	a, ok := c.adapters[s.Adapter]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAdapter, s.Adapter)
	}
	ch := c.newChannel(a, s.ID)
	ch.isDM = s.IsDM
	return ch, nil
}

type serializedChannel struct {
	Type    string `json:"_type"`
	Adapter string `json:"adapterName"`
	ID      string `json:"id"`
	IsDM    bool   `json:"isDM"`
}

// asThread treats the channel as a thread for the posting helpers it shares
// with Thread.
func (ch *Channel) asThread() *Thread {
	return &Thread{chat: ch.chat, adapter: ch.adapter, id: ch.id, channelID: ch.id, isDM: ch.isDM, visibility: VisibilityUnknown}
}
