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
