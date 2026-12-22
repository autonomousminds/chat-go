package chat

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// threadQueue handles the messages of one thread, or of one channel under
// LockChannel, one turn at a time: whoever holds the lock handles its own
// message and those that others put in the queue meanwhile.
type threadQueue struct {
	c        *Chat
	a        Adapter
	strategy Strategy // Queue, Debounce or Burst
	key      string   // of the lock and of the queue in the state store
}

// work is what the holder of the lock does. The messages it returns are out
// of the queue and had no turn, because the lock was lost or ctx ended.
type work func(ctx context.Context, hb *heartbeat) (left []*Message, err error)

// handle gives m a turn, or queues it when the lock is taken. It returns when
// it has let go of the lock.
func (q *threadQueue) handle(ctx context.Context, m *Message, d *delivery) error {
	started := time.Now()
	lock, err := q.c.acquireLock(ctx, q.a, q.key)
	if err != nil {
		return fmt.Errorf("chat: locking %s: %w", q.key, err)
	}
	if lock != nil {
		d.arrival.settle()
		return q.hold(ctx, lock, func(ctx context.Context, hb *heartbeat) ([]*Message, error) {
			return q.start(ctx, hb, m, started)
		})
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
	if err := q.enqueue(ctx, m, time.Now(), q.c.cfg.Concurrency.MaxQueueSize); err != nil {
		return err
	}
	d.arrival.settle()
	// The holder may have found the queue empty and let go between our
	// failed attempt and the enqueue. Take the lock again so the queue
	// never sits unlocked with nobody to drain it.
	if lock, err = q.c.acquireLock(ctx, q.a, q.key); err != nil || lock == nil {
		return err
	}
	return q.hold(ctx, lock, q.drain)
}

// hold does w under the lock, which is q's, and releases it. A message that
// is queued after w has found the queue empty, but before the lock is free,
// has nobody to handle it, so hold looks again once the lock is free. It also
// takes the lock again for messages that w left when it lost the lock.
func (q *threadQueue) hold(ctx context.Context, lock *Lock, w work) error {
	for {
		left, err := q.underLock(ctx, lock, w)
		switch {
		case len(left) > 0:
			if err != nil {
				q.c.reportError(ctx, err)
			}
			if lock, err = q.relock(ctx, left); lock == nil {
				return err
			}
			w = func(ctx context.Context, hb *heartbeat) ([]*Message, error) {
				if left := q.dispatch(ctx, hb, left); len(left) > 0 {
					return left, nil
				}
				return q.drain(ctx, hb)
			}
		case err != nil:
			return err
		default:
			if lock, err = q.lockAgain(ctx); err != nil || lock == nil {
				return err
			}
			w = q.drain
		}
	}
}

// lockAgain takes the lock when there are messages in the queue. It returns no
// lock when there are none, or when a new holder handles them.
func (q *threadQueue) lockAgain(ctx context.Context) (*Lock, error) {
	depth, err := q.c.state.QueueDepth(ctx, q.key)
	if err != nil || depth == 0 {
		return nil, err
	}
	return q.c.acquireLock(ctx, q.a, q.key)
}

// underLock does w and releases the lock. Messages that Shutdown kept from
// having a turn go back to the queue first, before the next holder can look
// at it.
func (q *threadQueue) underLock(ctx context.Context, lock *Lock, w work) (left []*Message, err error) {
	err = q.c.withLock(ctx, lock, func(hb *heartbeat) error {
		var err error
		left, err = w(ctx, hb)
		if ctx.Err() != nil && len(left) > 0 && !hb.lost() {
			err = errors.Join(err, context.Cause(ctx), q.requeue(ctx, left))
			left = nil
		}
		return err
	})
	return left, err
}

// start handles m, the first message of a new lock holder, and the messages
// queued around it. Messages that an earlier holder left behind, such as one
// that Shutdown stopped, go before m. Those that came in since started, a time
// before the lock was taken, go after it.
func (q *threadQueue) start(ctx context.Context, hb *heartbeat, m *Message, started time.Time) ([]*Message, error) {
	if q.strategy != Queue {
		// All messages wait in the store, where they survive a crash. A limit
		// here would drop the ones left behind, which this holder is about to
		// handle.
		if err := q.enqueue(ctx, m, started, math.MaxInt32); err != nil {
			return nil, err
		}
		own := &QueueEntry{Message: m, EnqueuedAt: started}
		if q.strategy == Debounce {
			return q.debounce(ctx, hb, own)
		}
		if err := sleep(ctx, q.c.cfg.Concurrency.Debounce); err != nil {
			return nil, err
		}
		return q.empty(ctx, hb, nil, own)
	}
	queued, err := q.dequeue(ctx, false)
	if err != nil {
		q.c.reportError(ctx, err) // m can still be handled
	}
	i := queuedSince(queued, started)
	before, after := messagesOf(queued[:i]), queued[i:]
	// The messages left behind have a turn of their own, as they would have
	// had before m came in.
	if left := q.dispatch(ctx, hb, before); len(left) > 0 || hb.lost() {
		return append(append(left, m), messagesOf(after)...), nil
	}
	if left := q.dispatch(ctx, hb, []*Message{m}); len(left) > 0 {
		return append(left, messagesOf(after)...), nil
	}
	// Those that came in since waited for m's turn, like any in the queue.
	after = slices.DeleteFunc(after, func(e *QueueEntry) bool { return q.expired(ctx, e, false) })
	return q.empty(ctx, hb, messagesOf(after), nil)
}

// drain handles the messages in the queue the way the strategy does.
func (q *threadQueue) drain(ctx context.Context, hb *heartbeat) ([]*Message, error) {
	if q.strategy == Debounce {
		return q.debounce(ctx, hb, nil)
	}
	return q.empty(ctx, hb, nil, nil)
}

// empty handles queued messages until the queue is empty, a batch at a time.
// The first batch starts with the messages in batch, which are already out of
// the queue. Own is the entry of the message that began the wait of Burst, or
// nil when there was no wait.
func (q *threadQueue) empty(ctx context.Context, hb *heartbeat, batch []*Message, own *QueueEntry) ([]*Message, error) {
	for !hb.lost() {
		var err error
		if batch, err = q.take(ctx, batch, own, own != nil); err != nil || len(batch) == 0 {
			return nil, err
		}
		if left := q.dispatch(ctx, hb, batch); len(left) > 0 {
			return left, nil
		}
		batch, own = nil, nil
	}
	q.c.log.WarnContext(ctx, "chat: stopped draining the queue after losing the lock", "lock", q.key)
	return batch, nil
}

// debounce handles queued messages until the queue is empty, waiting for the
// debounce period before each batch. Own is the entry of the message that
// began the wait, or nil when there is none.
func (q *threadQueue) debounce(ctx context.Context, hb *heartbeat, own *QueueEntry) ([]*Message, error) {
	var batch []*Message
	for {
		if err := sleep(ctx, q.c.cfg.Concurrency.Debounce); err != nil {
			return batch, err
		}
		if hb.lost() {
			q.c.log.WarnContext(ctx, "chat: stopped debouncing after losing the lock", "lock", q.key)
			return batch, nil
		}
		had := len(batch)
		var err error
		if batch, err = q.take(ctx, batch, own, true); err != nil || len(batch) == 0 {
			return nil, err
		}
		if len(batch) > had && q.waiting(ctx) {
			continue // more arrived while dequeueing: keep waiting
		}
		if left := q.dispatch(ctx, hb, batch); len(left) > 0 || hb.lost() {
			return left, nil // without another wait, so that hold can go on
		}
		batch = nil
	}
}

// dispatch runs a turn for each thread that has messages in batch: the
// thread's newest message, with its others as Skipped. Under LockChannel a
// queue holds the messages of several threads; if one thread's turn outlives
// the lock, dispatch returns the others' messages. When ctx ends it returns
// all that have not had their turn.
func (q *threadQueue) dispatch(ctx context.Context, hb *heartbeat, batch []*Message) (left []*Message) {
	for len(batch) > 0 {
		if ctx.Err() != nil {
			// A handler would fail at once, and nobody would answer.
			return batch
		}
		newest := slices.IndexFunc(batch, func(m *Message) bool {
			all := sameThread(batch, m.ThreadID)
			return m == all[len(all)-1]
		})
		m := batch[newest]
		if err := q.c.dispatchLocked(ctx, hb, q.a, m.ThreadID, m, sameThread(batch[:newest], m.ThreadID)); err != nil {
			q.c.reportError(ctx, err)
		}
		batch = slices.DeleteFunc(batch, func(o *Message) bool { return o.ThreadID == m.ThreadID })
		if hb.lost() {
			return batch
		}
	}
	return nil
}

// relock takes the lock again to handle the messages left over when it was
// lost. When it returns no lock it has dealt with them itself: it puts them
// back in the queue when Shutdown has cancelled ctx, and handles them without
// the lock when the state store fails.
func (q *threadQueue) relock(ctx context.Context, left []*Message) (*Lock, error) {
	lock, err := q.waitForLock(ctx)
	if ctx.Err() != nil {
		err = errors.Join(context.Cause(ctx), q.requeue(ctx, left))
		if lock != nil { // it came just before the end
			err = errors.Join(err, q.c.state.ReleaseLock(context.WithoutCancel(ctx), lock))
		}
		return nil, err
	}
	if err != nil {
		// Better answered without the lock than not at all.
		err = fmt.Errorf("chat: locking %s again: %w", q.key, err)
		if left := q.dispatch(ctx, unlocked(), left); len(left) > 0 {
			err = errors.Join(err, q.requeue(ctx, left))
		}
		return nil, err
	}
	return lock, nil
}

// waitForLock takes the lock as soon as it is free.
func (q *threadQueue) waitForLock(ctx context.Context) (*Lock, error) {
	for {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		lock, err := q.c.state.AcquireLock(ctx, q.key, lockTTL)
		if err != nil || lock != nil {
			return lock, err
		}
		if err := sleep(ctx, time.Second); err != nil {
			return nil, err
		}
	}
}

// full reports whether the queue turns new messages away.
func (q *threadQueue) full(ctx context.Context) (bool, error) {
	cc := q.c.cfg.Concurrency
	if q.strategy == Debounce || !cc.DropNewestWhenFull {
		return false, nil
	}
	depth, err := q.c.state.QueueDepth(ctx, q.key)
	return depth >= cc.MaxQueueSize, err
}

// waiting reports whether there are messages in the queue.
func (q *threadQueue) waiting(ctx context.Context) bool {
	depth, err := q.c.state.QueueDepth(ctx, q.key)
	if err != nil {
		q.c.reportError(ctx, err)
	}
	return depth > 0
}

// enqueue puts m, which came in at the time at, at the end of the queue.
func (q *threadQueue) enqueue(ctx context.Context, m *Message, at time.Time, maxSize int) error {
	depth, err := q.c.state.Enqueue(ctx, q.key, QueueEntry{Message: m, EnqueuedAt: at, ExpiresAt: time.Now().Add(q.ttl())}, maxSize)
	if err != nil {
		return err
	}
	q.c.record(ctx, TelemetryEvent{Type: EventMessageEnqueued, Platform: q.a.Name(), Strategy: q.strategy, Depth: depth})
	return nil
}

// requeue puts messages back at the front of the queue when Shutdown has
// cancelled ctx, for another process or the next start to handle.
func (q *threadQueue) requeue(ctx context.Context, messages []*Message) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	now := time.Now()
	// A message that is asking for the lock came in later, though perhaps
	// before now. By this time the next holder tells which goes first.
	came := now.Add(-5 * time.Second)
	entries := make([]QueueEntry, len(messages))
	for i, m := range messages {
		entries[i] = QueueEntry{Message: m, EnqueuedAt: came, ExpiresAt: now.Add(q.ttl())}
	}
	if s, ok := q.c.state.(QueueRestorer); ok {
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

// take empties the queue and returns batch with its unexpired messages,
// oldest first. It fails only when it has no message to return, and reports
// the error otherwise. Own, if not nil, is the entry of the lock holder's own
// message: others may have been queued between taking the lock and queueing
// it, and those go after it. Waited is as in expired.
func (q *threadQueue) take(ctx context.Context, batch []*Message, own *QueueEntry, waited bool) ([]*Message, error) {
	entries, err := q.dequeue(ctx, waited)
	if err != nil {
		if len(batch) == 0 {
			return nil, err
		}
		q.c.reportError(ctx, err)
	}
	if own != nil {
		at := slices.IndexFunc(entries, func(e *QueueEntry) bool {
			return e.Message.ID == own.Message.ID && e.EnqueuedAt.UnixMilli() == own.EnqueuedAt.UnixMilli()
		})
		if i := queuedSince(entries, own.EnqueuedAt); i < at {
			e := entries[at]
			entries = slices.Insert(slices.Delete(entries, at, at+1), i, e)
		}
	}
	return append(batch, messagesOf(entries)...), nil
}

// dequeue empties the queue and returns its unexpired entries, oldest first.
// What it took is no longer in the queue, so when the store fails part-way it
// reports the error and returns the entries it has.
func (q *threadQueue) dequeue(ctx context.Context, waited bool) ([]*QueueEntry, error) {
	var out []*QueueEntry
	for {
		e, err := q.c.state.Dequeue(ctx, q.key)
		if err != nil {
			err = fmt.Errorf("chat: dequeueing %s: %w", q.key, err)
			if len(out) == 0 {
				return nil, err
			}
			q.c.reportError(ctx, err)
			return out, nil
		}
		if e == nil {
			return out, nil
		}
		if e.Message == nil || q.expired(ctx, e, waited) {
			continue
		}
		e.Message = q.c.rehydrate(q.a, e.Message)
		out = append(out, e)
	}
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

// queuedSince returns the index of the first entry that was queued at or after
// t, or the number of entries when there is none. Stores keep milliseconds.
func queuedSince(entries []*QueueEntry, t time.Time) int {
	i := slices.IndexFunc(entries, func(e *QueueEntry) bool { return e.EnqueuedAt.UnixMilli() >= t.UnixMilli() })
	if i < 0 {
		return len(entries)
	}
	return i
}

func messagesOf(entries []*QueueEntry) []*Message {
	out := make([]*Message, len(entries))
	for i, e := range entries {
		out[i] = e.Message
	}
	return out
}

func sameThread(ms []*Message, threadID string) []*Message {
	var out []*Message
	for _, m := range ms {
		if m.ThreadID == threadID {
			out = append(out, m)
		}
	}
	return out
}
