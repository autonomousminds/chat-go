package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/autonomousminds/chat-go/internal/deleted"
)

// Thread history is kept in the state store for adapters whose platform API
// cannot fetch past messages (Traits.PersistThreadHistory). The key prefix
// and format match the TypeScript SDK's.
const (
	historyKeyPrefix = "msg-history:"
	historyMax       = 100
	historyTTL       = 7 * 24 * time.Hour
)

// ThreadHistory returns the newest limit messages the Chat recorded for a
// thread, oldest first; limit 0 returns all. The Chat records history only
// for adapters whose Traits ask for it (PersistThreadHistory), so an adapter
// of a platform without a history API can still look back, as the WhatsApp
// adapter does to find the message its typing indicator answers.
func ThreadHistory(ctx context.Context, s ListStore, threadID string, limit int) ([]*Message, error) {
	return history(ctx, s, threadID, limit)
}

// fetchFunc fetches a page of a thread's or channel's messages.
type fetchFunc func(ctx context.Context, id string, opts FetchOptions) (*MessagePage, error)

// messages iterates over the messages of t in the direction opts asks for,
// fetching pages as the loop goes. When the platform has none and the adapter
// has its history in the state store, it iterates over that.
func (t *Thread) messages(ctx context.Context, opts FetchOptions, fetch fetchFunc) iter.Seq2[*Message, error] {
	ordered := func(msgs []*Message) []*Message {
		if opts.Direction == Forward {
			return msgs
		}
		msgs = slices.Clone(msgs) // pages are oldest first
		slices.Reverse(msgs)
		return msgs
	}
	return paginate(func(cursor string) ([]*Message, string, error) {
		opts := opts
		opts.Cursor = cursor
		page, err := fetch(ctx, t.id, opts)
		if err != nil {
			return nil, "", err
		}
		if page, err = t.historyPage(ctx, page, FetchOptions{Cursor: cursor}); err != nil {
			return nil, "", err
		}
		return ordered(page.Messages), page.NextCursor, nil
	})
}

// paginate iterates over the items of all pages. It stops at an error or a
// page that leads nowhere new. An empty page does not stop it: an adapter
// may have left out everything the page held.
func paginate[T any](fetch func(cursor string) (items []T, next string, err error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		cursor := ""
		for {
			items, next, err := fetch(cursor)
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, item := range items {
				if !yield(item, nil) {
					return
				}
			}
			if next == "" || next == cursor {
				return
			}
			cursor = next
		}
	}
}

// historyPage returns page, or when it is empty and the adapter has its
// history in the state store, a page of that history: the newest opts.Limit
// messages going backward, the oldest going forward.
func (t *Thread) historyPage(ctx context.Context, page *MessagePage, opts FetchOptions) (*MessagePage, error) {
	if len(page.Messages) > 0 || page.NextCursor != "" || opts.Cursor != "" || !t.chat.traits(t.adapter).PersistThreadHistory {
		return page, nil
	}
	cached, err := t.storedHistory(ctx)
	if err != nil {
		return nil, err
	}
	if opts.Limit > 0 && len(cached) > opts.Limit {
		if opts.Direction == Forward {
			cached = cached[:opts.Limit]
		} else {
			cached = cached[len(cached)-opts.Limit:]
		}
	}
	return &MessagePage{Messages: cached}, nil
}

// storedHistory returns the recorded history of t, oldest first, with each
// message's attachments rehydrated so they can be downloaded.
func (t *Thread) storedHistory(ctx context.Context) ([]*Message, error) {
	msgs, err := history(ctx, t.chat.state, t.id, 0)
	if err != nil {
		return nil, err
	}
	if !t.wholeChannel {
		msgs = slices.DeleteFunc(msgs, t.inOtherThread)
	}
	for i, m := range msgs {
		msgs[i] = t.chat.rehydrate(t.adapter, m)
	}
	return msgs, nil
}

// inOtherThread reports whether m is of another thread of the channel whose
// ID t has. The two share a record: in a Telegram forum, the chat's ID is also
// that of its General topic.
func (t *Thread) inOtherThread(m *Message) bool {
	if m.ThreadID == "" || m.ThreadID == t.id {
		return false
	}
	channelID, err := t.adapter.ChannelID(m.ThreadID)
	return err == nil && channelID == t.id
}

// appendHistory records m in the history of id, without its raw payload.
func (c *Chat) appendHistory(ctx context.Context, id string, m *Message) error {
	stored := *m
	stored.Raw = nil
	for p := &stored; p.ReplyTo != nil; p = p.ReplyTo {
		reply := *p.ReplyTo
		reply.Raw = nil
		p.ReplyTo = &reply
	}
	data, err := json.Marshal(&stored)
	if err != nil {
		return err
	}
	failed := false
	err = insistOn(ctx, c, func() error {
		if failed && m.ID != "" {
			// The store may have appended m before the call failed.
			recorded, err := history(ctx, c.state, id, 0)
			if err != nil {
				return err
			}
			// The ID alone may be of an earlier time: on the web, a user can
			// send a message again.
			if slices.ContainsFunc(recorded, func(r *Message) bool {
				return r.ID == m.ID && r.Metadata.DateSent.Equal(m.Metadata.DateSent)
			}) {
				return nil
			}
		}
		err := c.state.AppendToList(ctx, historyKeyPrefix+id, data, historyMax, historyTTL)
		failed = failed || err != nil
		return err
	})
	if err != nil {
		return fmt.Errorf("chat: recording history of %s: %w", id, err)
	}
	return nil
}

// forgetMessage leaves m out of the history of id from now on.
func (c *Chat) forgetMessage(ctx context.Context, id string, m *Message) error {
	err := insistOn(ctx, c, func() error {
		return deleted.Add(ctx, c.state, id, m.ID)
	})
	if err != nil {
		return fmt.Errorf("chat: recording that %s was deleted from %s: %w", m.ID, id, err)
	}
	return nil
}

// history returns the newest limit recorded messages of id that were not
// deleted, oldest first; limit 0 returns all.
func history(ctx context.Context, s ListStore, id string, limit int) ([]*Message, error) {
	raw, err := s.List(ctx, historyKeyPrefix+id)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	gone, err := deleted.IDs(ctx, s, id)
	if err != nil {
		return nil, err
	}
	out := make([]*Message, 0, len(raw))
	for _, r := range raw {
		var m Message
		if err := json.Unmarshal(r, &m); err != nil {
			return nil, fmt.Errorf("chat: decoding history of %s: %w", id, err)
		}
		if !gone[m.ID] {
			out = append(out, &m)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
