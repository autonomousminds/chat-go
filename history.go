package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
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
func ThreadHistory(ctx context.Context, s StateStore, threadID string, limit int) ([]*Message, error) {
	return history(ctx, s, threadID, limit)
}

// historyPage returns page, or when it is empty and a has its history in
// the state store, a page of that history for id: the newest opts.Limit
// messages going backward, the oldest going forward.
func (c *Chat) historyPage(ctx context.Context, a Adapter, id string, page *MessagePage, opts FetchOptions) (*MessagePage, error) {
	if len(page.Messages) > 0 || opts.Cursor != "" || !c.traits(a).PersistThreadHistory {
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
func appendHistory(ctx context.Context, s StateStore, id string, m *Message) error {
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
	if err := s.AppendToList(ctx, historyKeyPrefix+id, data, historyMax, historyTTL); err != nil {
		return fmt.Errorf("chat: recording history of %s: %w", id, err)
	}
	return nil
}

// history returns the newest limit recorded messages of id, oldest first;
// limit 0 returns all.
func history(ctx context.Context, s StateStore, id string, limit int) ([]*Message, error) {
	raw, err := s.List(ctx, historyKeyPrefix+id)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(raw) > limit {
		raw = raw[len(raw)-limit:]
	}
	out := make([]*Message, 0, len(raw))
	for _, r := range raw {
		var m Message
		if err := json.Unmarshal(r, &m); err != nil {
			return nil, fmt.Errorf("chat: decoding history of %s: %w", id, err)
		}
		out = append(out, &m)
	}
	return out, nil
}
