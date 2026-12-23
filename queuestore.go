package chat

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// This file has what threadQueue does with the queue in the state store, whose
// calls may fail after the store has made them.

// enqueue puts e, the entry of the message of d, at the end of the queue. The
// store may have queued e before a call failed, which d.copies counts. The next
// one must not push another message out.
func (q *threadQueue) enqueue(ctx context.Context, e QueueEntry, d *delivery) error {
	depth, err := insist(ctx, q.c, func() (int, error) {
		depth, err := q.c.state.Enqueue(ctx, q.key, e, d.maxQueue+min(d.copies, math.MaxInt32-d.maxQueue))
		if err != nil {
			d.copies++
		}
		return depth, err
	})
	if err != nil {
		return err
	}
	q.c.record(ctx, TelemetryEvent{Type: EventMessageEnqueued, Platform: q.a.Name(), Strategy: q.strategy, Depth: depth})
	return nil
}

// dequeue empties the queue and returns its unexpired entries, oldest first:
// those left behind, which are the first ones, as many as left, and any that
// were put back since; and those after them. What it took is no longer in the
// queue, so when the store fails part-way it reports the error and returns the
// entries it has.
func (q *threadQueue) dequeue(ctx context.Context, left int, waited bool) (before, after []*QueueEntry, err error) {
	for n := 0; ; n++ {
		e, err := q.dequeueOne(ctx)
		if err != nil {
			err = fmt.Errorf("chat: dequeueing %s: %w", q.key, err)
			if len(before)+len(after) == 0 {
				return nil, nil, err
			}
			q.c.reportError(ctx, err)
			return before, after, nil
		}
		if e == nil {
			return before, after, nil
		}
		if e.Message == nil || q.expired(ctx, e, waited) {
			continue
		}
		if slices.ContainsFunc(before, e.same) || slices.ContainsFunc(after, e.same) {
			continue // queued by a call that seemed to fail and was made again
		}
		e.Message = q.c.rehydrate(q.a, e.Message)
		if n < left || e.EnqueuedAt.Equal(putBack) {
			before = append(before, e)
		} else {
			after = append(after, e)
		}
	}
}

// dequeueOne takes the first entry from the queue, or returns nil when there is
// none.
func (q *threadQueue) dequeueOne(ctx context.Context) (*QueueEntry, error) {
	failed := false
	return insist(ctx, q.c, func() (*QueueEntry, error) {
		if failed {
			// The store may have removed an entry before the call failed. Do
			// not risk another before it answers again.
			if depth, err := q.c.state.QueueDepth(ctx, q.key); err != nil || depth == 0 {
				return nil, err
			}
		}
		e, err := q.c.state.Dequeue(ctx, q.key)
		failed = err != nil
		return e, err
	})
}

// requeue puts messages back at the front of the queue when Shutdown has
// cancelled ctx, for another process or the next start to handle.
func (q *threadQueue) requeue(ctx context.Context, messages []*QueueEntry) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	entries := make([]QueueEntry, len(messages))
	for i, e := range messages {
		entries[i] = newEntry(e.Message, q.ttl())
		entries[i].EnqueuedAt = putBack
	}
	if s, ok := q.c.cfg.State.(QueueRestorer); ok {
		if err := s.RestoreQueue(ctx, q.key, entries); err != nil {
			return fmt.Errorf("chat: queueing %d messages again: %w", len(messages), err)
		}
		return nil
	}
	return q.requeueLast(ctx, entries)
}

// requeueLast puts entries at the end of the queue, behind those that were
// queued meanwhile: taking these out to restore the order could lose them if
// the store is slow. So a thread's handler may get the older message as the
// newest, with the newer one in Thread.Skipped.
func (q *threadQueue) requeueLast(ctx context.Context, entries []QueueEntry) error {
	depth, err := q.c.state.QueueDepth(ctx, q.key)
	errs := []error{err}
	size := max(q.c.cfg.Concurrency.MaxQueueSize, depth) + len(entries)
	for _, e := range entries {
		if _, err := q.c.state.Enqueue(ctx, q.key, e, size); err != nil {
			errs = append(errs, fmt.Errorf("chat: queueing message %s again: %w", e.Message.ID, err))
		}
	}
	return errors.Join(errs...)
}

// full reports whether the queue turns new messages away.
func (q *threadQueue) full(ctx context.Context) (bool, error) {
	cc := q.c.cfg.Concurrency
	if q.strategy == Debounce || !cc.DropNewestWhenFull {
		return false, nil
	}
	depth, err := q.depth(ctx)
	return depth >= cc.MaxQueueSize, err
}

// depth returns the number of messages in the queue.
func (q *threadQueue) depth(ctx context.Context) (int, error) {
	return insist(ctx, q.c, func() (int, error) { return q.c.state.QueueDepth(ctx, q.key) })
}

// waiting reports whether there are messages in the queue.
func (q *threadQueue) waiting(ctx context.Context) bool {
	depth, err := q.c.state.QueueDepth(ctx, q.key)
	if err != nil {
		q.c.reportError(ctx, err)
	}
	return depth > 0
}

// expired reports whether e has waited too long to be handled, and logs it.
// Waited says whether e had the wait of Debounce or Burst, which its time to
// live does not count.
func (q *threadQueue) expired(ctx context.Context, e *QueueEntry, waited bool) bool {
	at := e.ExpiresAt
	if !waited {
		at = at.Add(q.c.cfg.Concurrency.QueueEntryTTL - q.ttl())
	}
	if !time.Now().After(at) {
		return false
	}
	q.c.log.InfoContext(ctx, "chat: queued message expired", "thread", e.Message.ThreadID, "message", e.Message.ID)
	return true
}

// ttl is how long an entry may stay in the queue. The wait of Debounce or
// Burst must not make it stale; expired takes that off again for one that had
// no wait.
func (q *threadQueue) ttl() time.Duration {
	cc := q.c.cfg.Concurrency
	if q.strategy == Queue {
		return cc.QueueEntryTTL
	}
	return cc.QueueEntryTTL + cc.Debounce
}

// putBack is the EnqueuedAt of a message that Shutdown put back. It goes
// before the message of the next lock holder, even if that one asked for the
// lock earlier.
var putBack = time.UnixMilli(0)

func newEntry(m *Message, ttl time.Duration) QueueEntry {
	now := time.Now()
	return QueueEntry{Message: m, EnqueuedAt: now, ExpiresAt: now.Add(ttl)}
}

// same reports whether o is the entry of the same message, queued twice.
func (e *QueueEntry) same(o *QueueEntry) bool {
	return e.Message.ID != "" && e.Message.ID == o.Message.ID && e.Message.ThreadID == o.Message.ThreadID && e.EnqueuedAt.Equal(o.EnqueuedAt)
}

// postpone lets entries that are out of the queue live longer by d, which they
// spent waiting for the turn of another message and not for the state store.
func postpone(entries []*QueueEntry, d time.Duration) {
	for _, e := range entries {
		e.ExpiresAt = e.ExpiresAt.Add(d)
	}
}

func messagesOf(entries []*QueueEntry) []*Message {
	out := make([]*Message, len(entries))
	for i, e := range entries {
		out[i] = e.Message
	}
	return out
}

func sameThread(entries []*QueueEntry, threadID string) []*QueueEntry {
	var out []*QueueEntry
	for _, e := range entries {
		if e.Message.ThreadID == threadID {
			out = append(out, e)
		}
	}
	return out
}
