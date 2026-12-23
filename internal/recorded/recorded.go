// Package recorded completes what an adapter's process has seen of a thread
// with the history the Chat records in the state store, for platforms that
// cannot be asked for past messages. The process sees nothing of what came
// before it started or went to another server.
package recorded

import (
	"context"

	chat "github.com/autonomousminds/chat-go"
)

// Merge returns the messages the Chat recorded under id for which keep is
// true, or all when keep is nil, followed by those in seen that it did not record. A message in both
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
		if !have[m.ID] && (keep == nil || keep(m)) {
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
