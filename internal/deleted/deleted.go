// Package deleted keeps the IDs of the messages that are gone from a thread:
// those the bot deleted, and those that an edit replaced by another message.
// They are a list of their own in the state store, next to the history that
// the Chat records, as the entries of a list cannot be removed.
package deleted

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

const (
	keyPrefix = "msg-history-deleted:"
	// maxIDs is as many as the messages in a recorded history.
	maxIDs = 100
	// Every new message keeps the history for longer, so an old one can stay
	// in it for long.
	ttl = 365 * 24 * time.Hour
)

// A Store is the part of a chat.ListStore that keeps the IDs.
type Store interface {
	AppendToList(ctx context.Context, key string, value json.RawMessage, maxLength int, ttl time.Duration) error
	List(ctx context.Context, key string) ([]json.RawMessage, error)
}

// Add records that a message is gone from a thread.
func Add(ctx context.Context, s Store, threadID, messageID string) error {
	id, err := json.Marshal(messageID)
	if err != nil {
		return err
	}
	return s.AppendToList(ctx, keyPrefix+threadID, id, maxIDs, ttl)
}

// IDs returns the messages that are gone from a thread.
func IDs(ctx context.Context, s Store, threadID string) (map[string]bool, error) {
	list, err := s.List(ctx, keyPrefix+threadID)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(list))
	for _, raw := range list {
		var id string
		if err := json.Unmarshal(raw, &id); err != nil {
			return nil, fmt.Errorf("chat: decoding the deleted messages of %s: %w", threadID, err)
		}
		ids[id] = true
	}
	return ids, nil
}
