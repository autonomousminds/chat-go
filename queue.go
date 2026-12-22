package chat

import (
	"context"
	"fmt"
	"time"
)

// threadQueue handles the messages of one thread, or of one channel under
// LockChannel, one turn at a time: whoever holds the lock handles its own
// message and those that others put in the queue meanwhile.
//
// The platform sends a message once, so at any time somebody must have it:
//
//   - handle, until the message is in the queue or its turn is under way;
//   - the queue in the state store. The holder of the lock empties it, and
//     watch looks after it when there may be no holder;
//   - holder.taken, once the holder has taken it out of the queue, until its
//     turn is over.
type threadQueue struct {
	c        *Chat
	a        Adapter
	strategy Strategy // Queue, Debounce or Burst
	key      string   // of the lock and of the queue in the state store
}

// handle gives m a turn, or queues it when the lock is taken. It returns when
// it has let go of the lock.
//
// Until m is in the queue only this process has it, so while the state store
// fails handle tries again, for as long as m could have waited in the queue.
func (q *threadQueue) handle(ctx context.Context, m *Message, d *delivery) error {
	e := newEntry(m, q.ttl())
	for {
		err := q.accept(ctx, e, d)
		if err == nil || d.placed || ctx.Err() != nil || time.Now().Add(watchPeriod).After(e.ExpiresAt) {
			return err
		}
		q.c.reportError(ctx, err)
		if err := sleep(ctx, watchPeriod); err != nil {
			return err
		}
	}
}

// accept is one try of handle for the message of e. It sets d.placed when the
// message is in the queue, or its turn no longer depends on this try.
func (q *threadQueue) accept(ctx context.Context, e QueueEntry, d *delivery) error {
	if d.copies > 0 {
		// The message may be in the queue already, or even handled. Only
		// Enqueue can tell, so it can't have a turn before that.
		return q.join(ctx, e, d)
	}
	m := e.Message
	// Counted before asking for the lock: those that come in later go after m.
	// The time in an entry can't tell, as another machine's clock wrote it.
	left, err := q.c.state.QueueDepth(ctx, q.key)
	if err != nil {
		// Better in the wrong order than not handled: the platform does not
		// send m again.
		q.c.reportError(ctx, fmt.Errorf("chat: looking at the queue of %s: %w", q.key, err))
	}
	lock, _, err := q.c.acquireLock(ctx, q.a, q.key)
	if err != nil {
		return fmt.Errorf("chat: locking %s: %w", q.key, err)
	}
	if lock != nil {
		h := &holder{threadQueue: q}
		return h.hold(ctx, lock, func(ctx context.Context) error { return h.start(ctx, &ownEntry{e, left}, d) })
	}
	full, err := q.full(ctx)
	if err != nil {
		return err
	}
	if full {
		q.c.log.DebugContext(ctx, "chat: queue full, dropping message", "thread", m.ThreadID, "message", m.ID)
		q.c.record(ctx, TelemetryEvent{Type: EventMessageDropped, Platform: q.a.Name(), Strategy: q.strategy, Reason: "queue_full"})
		d.dropped = true
		return nil
	}
	d.maxQueue = q.c.cfg.Concurrency.MaxQueueSize
	return q.join(ctx, e, d)
}

// join puts e in the queue, and handles the queue if nobody has the lock.
func (q *threadQueue) join(ctx context.Context, e QueueEntry, d *delivery) error {
	if err := q.enqueue(ctx, e, d); err != nil {
		return err
	}
	d.place()
	// The holder may have found the queue empty and let go between our
	// failed attempt and the enqueue. Take the lock again so the queue
	// never sits unlocked with nobody to drain it.
	lock, _, err := q.c.acquireLock(ctx, q.a, q.key)
	if err != nil || lock == nil {
		q.watch(ctx)
		return err
	}
	h := &holder{threadQueue: q}
	return h.hold(ctx, lock, h.drain)
}
