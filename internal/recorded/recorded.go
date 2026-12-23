// Package recorded completes what an adapter's process has seen of a thread
// with the history the Chat records in the state store, for platforms that
// cannot be asked for past messages. The process sees nothing of what came
// before it started or went to another server.
package recorded

import (
	"context"
	"slices"
	"sync"

	chat "github.com/autonomousminds/chat-go"
)

// Merge returns the messages the Chat recorded under id for which keep is
// true, followed by those in seen that it did not record. A message in both
// is the one in seen, which has later edits. a makes the attachments of the
// recorded ones downloadable again, when it can. The caller sorts them.
func Merge(ctx context.Context, state chat.ListStore, a chat.Adapter, id string, seen []*chat.Message, keep func(*chat.Message) bool) ([]*chat.Message, error) {
	recorded, err := chat.ThreadHistory(ctx, state, id, 0)
	if err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(seen))
	for _, m := range seen {
		have[m.ID] = true
	}
	var out []*chat.Message
	for _, m := range recorded {
		// A failed write that was repeated can record a message twice.
		if !have[m.ID] && keep(m) {
			have[m.ID] = true
			rehydrate(a, m)
			out = append(out, m)
		}
	}
	return append(out, seen...), nil
}

// rehydrate restores the downloads of m and the messages it answers.
func rehydrate(a chat.Adapter, m *chat.Message) {
	r, ok := a.(chat.AttachmentRehydrater)
	for ; ok && m != nil; m = m.ReplyTo {
		for i, att := range m.Attachments {
			m.Attachments[i] = r.RehydrateAttachment(att)
		}
	}
}

// Deleted remembers the last messages that were deleted, as the Chat's record
// still has them. The zero value is empty. It is safe for concurrent use.
type Deleted struct {
	mu   sync.Mutex
	keys []string // oldest first
}

// maxDeleted is how many messages a Deleted remembers.
const maxDeleted = 1000

// Add records that the message with the key was deleted.
func (d *Deleted) Add(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.keys) == maxDeleted {
		d.keys = slices.Delete(d.keys, 0, 1)
	}
	d.keys = append(d.keys, key)
}

// Has reports whether the message with the key was deleted.
func (d *Deleted) Has(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Contains(d.keys, key)
}
