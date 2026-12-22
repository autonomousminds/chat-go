package chat

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// holder is a threadQueue while this process handles its messages, which it
// does under the lock. Only one goroutine uses it.
type holder struct {
	*threadQueue

	// hb tells whether the lock still holds.
	hb *heartbeat
	// taken are the messages that are out of the queue and have not had their
	// turn, in the order of their turns. Nobody else has them: they leave taken
	// by having their turn, by expiring, or by going back to the queue.
	taken []*QueueEntry
}

// hold does work under the lock and releases it, then goes on until it has no
// messages and the queue is empty. A message that is queued after work has
// found the queue empty, but before the lock is free, has nobody to handle it,
// so hold looks again once the lock is free. When the lock was lost with
// messages in taken, it takes the lock again for them. When it cannot tell that
// the queue is empty, it leaves a watch on it.
func (h *holder) hold(ctx context.Context, lock *Lock, work func(ctx context.Context) error) error {
	defer h.c.watches.hold(h.key)()
	for {
		err := h.underLock(ctx, lock, work)
		switch {
		case len(h.taken) > 0:
			if err != nil {
				h.c.reportError(ctx, err)
			}
			lock, err = h.relock(ctx)
		case err == nil:
			var depth int
			if depth, err = h.depth(ctx); err == nil && depth == 0 {
				return nil
			}
			if err == nil {
				lock, _, err = h.c.acquireLock(ctx, h.a, h.key)
			}
		}
		if err != nil || lock == nil { // or a new holder handles the queue
			h.watch(ctx)
			return err
		}
		work = h.drain
	}
}

// underLock does work and releases the lock. Messages that Shutdown kept from
// having a turn go back to the queue first, before the next holder can look
// at it.
func (h *holder) underLock(ctx context.Context, lock *Lock, work func(ctx context.Context) error) error {
	return h.c.withLock(ctx, lock, func(hb *heartbeat) error {
		h.hb = hb
		err := work(ctx)
		if ctx.Err() != nil && len(h.taken) > 0 && !hb.lost() {
			err = errors.Join(err, h.giveBack(ctx))
		}
		return err
	})
}

// start is the work of a holder that came with a message of its own. The first
// messages in the queue, as many as own.left, were there before the lock was
// taken: an earlier holder, such as one that Shutdown stopped, left them
// behind. They go before own, and those that came in since go after it.
func (h *holder) start(ctx context.Context, own *ownEntry, d *delivery) error {
	if h.strategy != Queue {
		return h.startWaiting(ctx, own, d)
	}
	before, after, err := h.dequeue(ctx, own.left, false)
	if err != nil {
		h.c.reportError(ctx, err) // own can still be handled
	}
	h.taken = slices.Concat(before, []*QueueEntry{&own.QueueEntry}, after)
	d.place()
	// The messages left behind have a turn of their own, as they would have
	// had before own came in.
	began := time.Now()
	done := h.dispatch(ctx, len(before))
	turns := time.Since(began)
	rest := h.taken[len(h.taken)-len(after)-1:]
	postpone(rest[:1], turns)
	if !done || h.hb.lost() {
		postpone(rest[1:], turns)
		return nil
	}
	if !h.dispatch(ctx, 1) {
		return nil
	}
	// Those that came in since waited for own's turn, like any in the queue.
	h.taken = slices.DeleteFunc(h.taken, func(e *QueueEntry) bool { return h.expired(ctx, e, false) })
	return h.empty(ctx, nil)
}

// startWaiting is start for Debounce and Burst. All messages wait in the store,
// where they survive a crash.
func (h *holder) startWaiting(ctx context.Context, own *ownEntry, d *delivery) error {
	// A limit here would drop the messages left behind, which this holder is
	// about to handle.
	d.maxQueue = math.MaxInt32
	if err := h.enqueue(ctx, own.QueueEntry, d); err != nil {
		return err
	}
	d.place()
	if h.strategy == Debounce {
		return h.debounce(ctx, own)
	}
	if err := sleep(ctx, h.c.cfg.Concurrency.Debounce); err != nil {
		return err
	}
	return h.empty(ctx, own)
}

// drain handles the messages in taken, and then those in the queue the way the
// strategy does.
func (h *holder) drain(ctx context.Context) error {
	if !h.dispatch(ctx, len(h.taken)) {
		return nil
	}
	if h.strategy == Debounce {
		return h.debounce(ctx, nil)
	}
	return h.empty(ctx, nil)
}

// recover is drain for messages that nobody handled in time. They have waited
// long enough, so the wait of Debounce does not start again: they could expire
// during it.
func (h *holder) recover(ctx context.Context) error {
	if err := h.take(ctx, nil, true); err != nil {
		return err
	}
	return h.drain(ctx)
}

// empty handles messages until the queue is empty, a batch at a time. The first
// batch starts with those in taken. Own is the entry of the message that began
// the wait of Burst, or nil when there was no wait.
func (h *holder) empty(ctx context.Context, own *ownEntry) error {
	for !h.hb.lost() {
		if err := h.take(ctx, own, own != nil); err != nil || len(h.taken) == 0 {
			return err
		}
		if !h.dispatch(ctx, len(h.taken)) {
			return nil
		}
		own = nil
	}
	h.c.log.WarnContext(ctx, "chat: stopped draining the queue after losing the lock", "lock", h.key)
	return nil
}

// debounce handles queued messages until the queue is empty, waiting for the
// debounce period before each batch. Own is the entry of the message that
// began the wait, or nil when there is none.
func (h *holder) debounce(ctx context.Context, own *ownEntry) error {
	for {
		if err := sleep(ctx, h.c.cfg.Concurrency.Debounce); err != nil {
			return err
		}
		if h.hb.lost() {
			h.c.log.WarnContext(ctx, "chat: stopped debouncing after losing the lock", "lock", h.key)
			return nil
		}
		had := len(h.taken)
		if err := h.take(ctx, own, true); err != nil || len(h.taken) == 0 {
			return err
		}
		if len(h.taken) > had && h.waiting(ctx) {
			continue // more arrived while dequeueing: keep waiting
		}
		if !h.dispatch(ctx, len(h.taken)) || h.hb.lost() {
			return nil // without another wait, so that hold can go on
		}
	}
}

// dispatch runs a turn for each thread that has messages among the first n of
// taken: the thread's newest message, with its others as Skipped. Under
// LockChannel a queue holds the messages of several threads. It tries a turn
// again that the state store kept from starting, until its messages expire.
//
// It reports whether all n are done with. When the lock is lost or ctx ends,
// the others stay in taken. What the messages after the n waited for is for the
// caller to say, with postpone.
func (h *holder) dispatch(ctx context.Context, n int) bool {
	for n > 0 {
		if ctx.Err() != nil || h.hb.lost() {
			// Without ctx a handler would fail at once, and nobody would answer.
			return false
		}
		batch := h.taken[:n]
		newest := slices.IndexFunc(batch, func(e *QueueEntry) bool {
			all := sameThread(batch, e.Message.ThreadID)
			return e == all[len(all)-1]
		})
		m := batch[newest].Message
		skipped := messagesOf(sameThread(batch[:newest], m.ThreadID))
		began := time.Now()
		if err := h.c.dispatchLocked(ctx, h.hb, h.a, m.ThreadID, m, skipped); err != nil {
			h.c.reportError(ctx, err)
			if errors.Is(err, errNotStarted) {
				if h.hb.unlocked() {
					return false // somebody else could get the lock meanwhile
				}
				_ = sleep(ctx, watchPeriod) // the loop looks at ctx
				if ctx.Err() == nil {
					n = h.drop(n, func(e *QueueEntry) bool { return h.expired(ctx, e, true) })
				}
				continue
			}
		}
		n = h.drop(n, func(e *QueueEntry) bool { return e.Message.ThreadID == m.ThreadID })
		postpone(h.taken[:n], time.Since(began))
	}
	return true
}

// drop takes those of the first n messages for which done is true out of taken,
// and returns how many of the n are left.
func (h *holder) drop(n int, done func(e *QueueEntry) bool) int {
	rest := h.taken[n:]
	kept := slices.DeleteFunc(slices.Clone(h.taken[:n]), done)
	h.taken = slices.Concat(kept, rest)
	return len(kept)
}

// relock takes the lock again, as soon as it is free, to handle the messages in
// taken when it was lost. It returns no lock when it has dealt with them
// itself: it puts them back in the queue when Shutdown has cancelled ctx, and
// drops them as they expire while the state store fails.
//
// When the store has failed for as long as a lock lasts, nobody can count on
// theirs any more. A message that is about to expire is then better answered
// without the lock than not at all, and takes the others with it.
func (h *holder) relock(ctx context.Context) (*Lock, error) {
	const period = time.Second
	var failing time.Time // since when the store has failed, or zero
	var err error
	for len(h.taken) > 0 {
		if ctx.Err() != nil {
			return nil, h.giveBack(ctx)
		}
		asked := time.Now()
		var lock *Lock
		lock, err = h.c.state.AcquireLock(ctx, h.key, lockTTL)
		if ctx.Err() != nil {
			err = h.giveBack(ctx)
			if lock != nil { // it came just before the end
				err = errors.Join(err, h.c.state.ReleaseLock(context.WithoutCancel(ctx), lock))
			}
			return nil, err
		}
		if lock != nil {
			h.dropExpired(ctx)
			return lock, nil
		}
		if err == nil {
			failing = time.Time{}
			_ = sleep(ctx, period) // the loop looks at ctx
			postpone(h.taken, time.Since(asked))
			continue
		}
		err = fmt.Errorf("chat: locking %s again: %w", h.key, err)
		if failing.IsZero() {
			failing = asked
			h.c.reportError(ctx, err) // once is enough for an outage
		}
		expiring := slices.ContainsFunc(h.taken, func(e *QueueEntry) bool { return time.Until(e.ExpiresAt) <= period })
		if expiring && time.Since(failing) >= lockTTL {
			h.hb = unlocked()
			h.dispatch(ctx, len(h.taken))
		}
		_ = sleep(ctx, period)
		if ctx.Err() == nil {
			h.dropExpired(ctx)
		}
	}
	return nil, err
}

// dropExpired takes the messages that have waited too long out of taken.
func (h *holder) dropExpired(ctx context.Context) {
	h.drop(len(h.taken), func(e *QueueEntry) bool { return h.expired(ctx, e, true) })
}

// giveBack puts the messages in taken back in the queue, because Shutdown has
// cancelled ctx. Its error says so.
func (h *holder) giveBack(ctx context.Context) error {
	err := errors.Join(context.Cause(ctx), h.requeue(ctx, h.taken))
	h.taken = nil
	return err
}

// take empties the queue into taken, without what has expired, oldest first. It
// fails only when taken is empty then, and reports the error otherwise. Own is
// the holder's own message, or nil: others may have been queued between taking
// the lock and queueing it, and those go after it. Waited is as in expired.
func (h *holder) take(ctx context.Context, own *ownEntry, waited bool) error {
	left := 0
	if own != nil {
		left = own.left
	}
	before, after, err := h.dequeue(ctx, left, waited)
	if err != nil {
		if len(h.taken) == 0 {
			return err
		}
		h.c.reportError(ctx, err)
	}
	if own != nil {
		if i := slices.IndexFunc(after, own.is); i > 0 {
			e := after[i]
			after = slices.Insert(slices.Delete(after, i, i+1), 0, e)
		}
	}
	h.taken = slices.Concat(h.taken, before, after)
	return nil
}

// ownEntry is the entry of the lock holder's own message.
type ownEntry struct {
	QueueEntry
	left int // the messages that were in the queue before the lock was taken
}

// is reports whether e is o, back from the store, which keeps milliseconds.
func (o *ownEntry) is(e *QueueEntry) bool {
	return e.Message.ID == o.Message.ID && e.EnqueuedAt.UnixMilli() == o.EnqueuedAt.UnixMilli()
}
