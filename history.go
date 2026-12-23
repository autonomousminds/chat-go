package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"time"
)

// Thread history is kept in the state store for adapters whose platform API
// cannot fetch past messages (Traits.PersistThreadHistory). The key prefix
// and format match the TypeScript SDK's.
const (
	historyKeyPrefix = "msg-history:"
	historyMax       = 100
	historyTTL       = 7 * 24 * time.Hour

	// The IDs of deleted messages are a list of their own, as the entries of
	// a list cannot be removed. Every new message keeps the history for
	// another historyTTL, so an old one can stay in it for long.
	deletedKeyPrefix = "msg-history-deleted:"
	deletedTTL       = 365 * 24 * time.Hour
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

// messages iterates over the messages of id in the direction opts asks for,
// fetching pages as the loop goes. When the platform has none and a has its
// history in the state store, it iterates over that.
func (c *Chat) messages(ctx context.Context, a Adapter, id string, opts FetchOptions, fetch fetchFunc) iter.Seq2[*Message, error] {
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
		page, err := fetch(ctx, id, opts)
		if err != nil {
			return nil, "", err
		}
		if page, err = c.historyPage(ctx, a, id, page, FetchOptions{Cursor: cursor}); err != nil {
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

// historyPage returns page, or when it is empty and a has its history in
// the state store, a page of that history for id: the newest opts.Limit
// messages going backward, the oldest going forward.
func (c *Chat) historyPage(ctx context.Context, a Adapter, id string, page *MessagePage, opts FetchOptions) (*MessagePage, error) {
	if len(page.Messages) > 0 || page.NextCursor != "" || opts.Cursor != "" || !c.traits(a).PersistThreadHistory {
		return page, nil
	}
	cached, err := c.storedHistory(ctx, a, id, 0)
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

// storedHistory returns the recorded history of id, like history, with
// each message's attachments rehydrated by a so they can be downloaded.
func (c *Chat) storedHistory(ctx context.Context, a Adapter, id string, limit int) ([]*Message, error) {
	msgs, err := history(ctx, c.state, id, limit)
	if err != nil {
		return nil, err
	}
	for i, m := range msgs {
		msgs[i] = c.rehydrate(a, m)
	}
	return msgs, nil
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

// forgetMessage leaves the message with an ID out of the history of id from
// now on.
func (c *Chat) forgetMessage(ctx context.Context, id, messageID string) error {
	err := insistOn(ctx, c, func() error {
		return c.state.AppendToList(ctx, deletedKeyPrefix+id, mustJSON(messageID), historyMax, deletedTTL)
	})
	if err != nil {
		return fmt.Errorf("chat: recording that %s was deleted from %s: %w", messageID, id, err)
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
	rawDeleted, err := s.List(ctx, deletedKeyPrefix+id)
	if err != nil {
		return nil, err
	}
	deleted := make(map[string]bool, len(rawDeleted))
	for _, r := range rawDeleted {
		var messageID string
		if err := json.Unmarshal(r, &messageID); err != nil {
			return nil, fmt.Errorf("chat: decoding the deleted messages of %s: %w", id, err)
		}
		deleted[messageID] = true
	}
	out := make([]*Message, 0, len(raw))
	for _, r := range raw {
		var m Message
		if err := json.Unmarshal(r, &m); err != nil {
			return nil, fmt.Errorf("chat: decoding history of %s: %w", id, err)
		}
		if !deleted[m.ID] {
			out = append(out, &m)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
