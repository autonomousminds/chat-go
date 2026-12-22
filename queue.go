package chat

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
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
type work func(ctx context.Context, hb *heartbeat) (left []*QueueEntry, err error)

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
	lock, err := q.c.acquireLock(ctx, q.a, q.key)
	if err != nil {
		return fmt.Errorf("chat: locking %s: %w", q.key, err)
	}
	if lock != nil {
		return q.hold(ctx, lock, func(ctx context.Context, hb *heartbeat) ([]*QueueEntry, error) {
			return q.start(ctx, hb, &ownEntry{e, left}, d)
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
	lock, err := q.c.acquireLock(ctx, q.a, q.key)
	if err != nil || lock == nil {
		q.watch(ctx)
		return err
	}
	return q.hold(ctx, lock, q.drain)
}

// hold does w under the lock, which is q's, and releases it. A message that
// is queued after w has found the queue empty, but before the lock is free,
// has nobody to handle it, so hold looks again once the lock is free. It also
// takes the lock again for messages that w left when it lost the lock. When it
// cannot tell that the queue is empty, it leaves a watch on it.
func (q *threadQueue) hold(ctx context.Context, lock *Lock, w work) error {
	defer q.c.watches.hold(q.key)()
	for {
		left, err := q.underLock(ctx, lock, w)
		switch {
		case len(left) > 0:
			if err != nil {
				q.c.reportError(ctx, err)
			}
			if lock, left, err = q.relock(ctx, left); lock == nil {
				q.watch(ctx)
				return err
			}
			w = func(ctx context.Context, hb *heartbeat) ([]*QueueEntry, error) {
				if left := q.dispatch(ctx, hb, left); len(left) > 0 {
					return left, nil
				}
				return q.drain(ctx, hb)
			}
		case err != nil:
			q.watch(ctx)
			return err
		default:
			depth, err := q.depth(ctx)
			if err == nil && depth == 0 {
				return nil
			}
			if err == nil {
				lock, err = q.c.acquireLock(ctx, q.a, q.key)
			}
			if err != nil || lock == nil { // or a new holder handles them
				q.watch(ctx)
				return err
			}
			w = q.drain
		}
	}
}

// watchPeriod is how often a queue is looked at while messages wait in it for
// another holder of the lock.
const watchPeriod = 5 * time.Second

// watch looks after the messages in the queue once nobody here does. The
// holder of the lock should handle them, but it may have crashed, or the state
// store may be down, and the platform does not send them again. The watch ends
// when the queue is empty, when it has handled the messages itself, or when
// they have expired. Shutdown does not wait for it.
func (q *threadQueue) watch(ctx context.Context) {
	q.watchUntil(context.WithoutCancel(ctx), time.Now().Add(q.ttl()))
}

func (q *threadQueue) watchUntil(ctx context.Context, end time.Time) {
	if !q.c.watches.add(q.key, end) {
		return
	}
	time.AfterFunc(watchPeriod, func() {
		// Taken off before looking: a message queued after that starts a
		// watch of its own.
		end := q.c.watches.remove(q.key)
		if q.c.work.isClosed() || time.Now().After(end) {
			return
		}
		// An error means that Shutdown was called just now, which ends the watch.
		_ = q.c.start(ctx, func(ctx context.Context) error { return q.look(ctx, end) })
	})
}

// look handles the messages in the queue if nobody has the lock, and otherwise
// goes on with the watch.
func (q *threadQueue) look(ctx context.Context, end time.Time) error {
	if q.c.watches.held(q.key) {
		// Even if its lock has lapsed: it may have older messages to handle.
		q.watchUntil(context.WithoutCancel(ctx), end)
		return nil
	}
	depth, err := q.c.state.QueueDepth(ctx, q.key)
	if err == nil && depth == 0 {
		return nil
	}
	var lock *Lock
	if err == nil {
		lock, err = q.c.state.AcquireLock(ctx, q.key, lockTTL)
	}
	if err != nil || lock == nil {
		q.watchUntil(context.WithoutCancel(ctx), end)
		return err
	}
	return q.hold(ctx, lock, q.recover)
}

// recover is drain for messages that nobody handled in time. They have waited
// long enough, so the wait of Debounce does not start again: they could expire
// during it.
func (q *threadQueue) recover(ctx context.Context, hb *heartbeat) ([]*QueueEntry, error) {
	batch, err := q.take(ctx, nil, nil, true)
	if err != nil {
		return nil, err
	}
	if left := q.dispatch(ctx, hb, batch); len(left) > 0 {
		return left, nil
	}
	return q.drain(ctx, hb)
}

// underLock does w and releases the lock. Messages that Shutdown kept from
// having a turn go back to the queue first, before the next holder can look
// at it.
func (q *threadQueue) underLock(ctx context.Context, lock *Lock, w work) (left []*QueueEntry, err error) {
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

// start handles the message of own, the first of a new lock holder, and the
// messages queued around it. The first ones, as many as own.left, were in the
// queue before the lock was taken: an earlier holder, such as one that Shutdown stopped,
// left them behind. They go before it, and those that came in since go after it.
func (q *threadQueue) start(ctx context.Context, hb *heartbeat, own *ownEntry, d *delivery) ([]*QueueEntry, error) {
	if q.strategy != Queue {
		// All messages wait in the store, where they survive a crash. A limit
		// here would drop the ones left behind, which this holder is about to
		// handle.
		d.maxQueue = math.MaxInt32
		if err := q.enqueue(ctx, own.QueueEntry, d); err != nil {
			return nil, err
		}
		d.place()
		if q.strategy == Debounce {
			return q.debounce(ctx, hb, own)
		}
		if err := sleep(ctx, q.c.cfg.Concurrency.Debounce); err != nil {
			return nil, err
		}
		return q.empty(ctx, hb, nil, own)
	}
	before, after, err := q.dequeue(ctx, own.left, false)
	if err != nil {
		q.c.reportError(ctx, err) // own can still be handled
	}
	d.place()
	// The messages left behind have a turn of their own, as they would have
	// had before own came in.
	began := time.Now()
	left := q.dispatch(ctx, hb, before)
	turns := time.Since(began)
	postpone([]*QueueEntry{&own.QueueEntry}, turns)
	if len(left) > 0 || hb.lost() {
		postpone(after, turns)
		return append(append(left, &own.QueueEntry), after...), nil
	}
	if left := q.dispatch(ctx, hb, []*QueueEntry{&own.QueueEntry}); len(left) > 0 {
		return append(left, after...), nil
	}
	// Those that came in since waited for own's turn, like any in the queue.
	after = slices.DeleteFunc(after, func(e *QueueEntry) bool { return q.expired(ctx, e, false) })
	return q.empty(ctx, hb, after, nil)
}

// drain handles the messages in the queue the way the strategy does.
func (q *threadQueue) drain(ctx context.Context, hb *heartbeat) ([]*QueueEntry, error) {
	if q.strategy == Debounce {
		return q.debounce(ctx, hb, nil)
	}
	return q.empty(ctx, hb, nil, nil)
}

// empty handles queued messages until the queue is empty, a batch at a time.
// The first batch starts with the messages in batch, which are already out of
// the queue. Own is the entry of the message that began the wait of Burst, or
// nil when there was no wait.
func (q *threadQueue) empty(ctx context.Context, hb *heartbeat, batch []*QueueEntry, own *ownEntry) ([]*QueueEntry, error) {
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
func (q *threadQueue) debounce(ctx context.Context, hb *heartbeat, own *ownEntry) ([]*QueueEntry, error) {
	var batch []*QueueEntry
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
// queue holds the messages of several threads. When the lock is lost or ctx
// ends, dispatch returns the messages that have not had their turn. It tries a
// turn again that the state store kept from starting, until its messages expire.
func (q *threadQueue) dispatch(ctx context.Context, hb *heartbeat, batch []*QueueEntry) (left []*QueueEntry) {
	for len(batch) > 0 {
		if ctx.Err() != nil || hb.lost() {
			// Without ctx a handler would fail at once, and nobody would answer.
			return batch
		}
		newest := slices.IndexFunc(batch, func(e *QueueEntry) bool {
			all := sameThread(batch, e.Message.ThreadID)
			return e == all[len(all)-1]
		})
		m := batch[newest].Message
		skipped := messagesOf(sameThread(batch[:newest], m.ThreadID))
		began := time.Now()
		if err := q.c.dispatchLocked(ctx, hb, q.a, m.ThreadID, m, skipped); err != nil {
			q.c.reportError(ctx, err)
			if errors.Is(err, errNotStarted) {
				if hb.unlocked() {
					return batch // somebody else could get the lock meanwhile
				}
				_ = sleep(ctx, watchPeriod) // the loop looks at ctx
				if ctx.Err() == nil {
					batch = q.unexpired(ctx, batch)
				}
				continue
			}
		}
		batch = slices.DeleteFunc(batch, func(e *QueueEntry) bool { return e.Message.ThreadID == m.ThreadID })
		postpone(batch, time.Since(began))
	}
	return nil
}

// relock takes the lock again, as soon as it is free, to handle the messages
// left over when it was lost, and returns those that have not expired. When it
// returns no lock it has dealt with them itself: it puts them back in the queue
// when Shutdown has cancelled ctx, and drops them as they expire while the state
// store fails.
//
// When the store has failed for as long as a lock lasts, nobody can count on
// theirs any more. A message that is about to expire is then better answered
// without the lock than not at all, and takes the others with it.
func (q *threadQueue) relock(ctx context.Context, left []*QueueEntry) (*Lock, []*QueueEntry, error) {
	const period = time.Second
	var failing time.Time // since when the store has failed, or zero
	var err error
	for len(left) > 0 {
		var lock *Lock
		asked := time.Now()
		if ctx.Err() == nil {
			lock, err = q.c.state.AcquireLock(ctx, q.key, lockTTL)
		}
		if ctx.Err() != nil {
			err = errors.Join(context.Cause(ctx), q.requeue(ctx, left))
			if lock != nil { // it came just before the end
				err = errors.Join(err, q.c.state.ReleaseLock(context.WithoutCancel(ctx), lock))
			}
			return nil, nil, err
		}
		if lock != nil {
			return lock, q.unexpired(ctx, left), nil
		}
		if err == nil {
			failing = time.Time{}
			_ = sleep(ctx, period) // the loop looks at ctx
			postpone(left, time.Since(asked))
			continue
		}
		err = fmt.Errorf("chat: locking %s again: %w", q.key, err)
		if failing.IsZero() {
			failing = asked
			q.c.reportError(ctx, err) // once is enough for an outage
		}
		expiring := slices.ContainsFunc(left, func(e *QueueEntry) bool { return time.Until(e.ExpiresAt) <= period })
		if expiring && time.Since(failing) >= lockTTL {
			left = q.dispatch(ctx, unlocked(), left)
		}
		_ = sleep(ctx, period)
		if ctx.Err() == nil {
			left = q.unexpired(ctx, left)
		}
	}
	return nil, nil, err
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
// the error otherwise. Own is the lock holder's own message, or nil: others
// may have been queued between taking the lock and queueing it, and those go
// after it. Waited is as in expired.
func (q *threadQueue) take(ctx context.Context, batch []*QueueEntry, own *ownEntry, waited bool) ([]*QueueEntry, error) {
	left := 0
	if own != nil {
		left = own.left
	}
	before, after, err := q.dequeue(ctx, left, waited)
	if err != nil {
		if len(batch) == 0 {
			return nil, err
		}
		q.c.reportError(ctx, err)
	}
	if own != nil {
		if i := slices.IndexFunc(after, own.is); i > 0 {
			e := after[i]
			after = slices.Insert(slices.Delete(after, i, i+1), 0, e)
		}
	}
	return append(append(batch, before...), after...), nil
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

// unexpired returns the entries that have not waited too long.
func (q *threadQueue) unexpired(ctx context.Context, entries []*QueueEntry) []*QueueEntry {
	return slices.DeleteFunc(entries, func(e *QueueEntry) bool { return q.expired(ctx, e, true) })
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

// watches are the queues that threadQueue.watch looks after, by key.
type watches struct {
	mu      sync.Mutex
	ends    map[string]time.Time // when each watch ends
	holders map[string]int       // the calls of threadQueue.hold that are running
}

// add makes the watch on key last until end at least, and reports whether it
// is a new one.
func (ws *watches) add(key string, end time.Time) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	old, found := ws.ends[key]
	if ws.ends == nil {
		ws.ends = make(map[string]time.Time)
	}
	if end.After(old) {
		ws.ends[key] = end
	}
	return !found
}

// remove takes off the watch on key and returns when it was to end.
func (ws *watches) remove(key string) time.Time {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	end := ws.ends[key]
	delete(ws.ends, key)
	return end
}

// hold marks that a holder in this process handles the queue of key, until the
// function it returns is called.
func (ws *watches) hold(key string) (done func()) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.holders == nil {
		ws.holders = make(map[string]int)
	}
	ws.holders[key]++
	return func() {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		if ws.holders[key]--; ws.holders[key] == 0 {
			delete(ws.holders, key)
		}
	}
}

// held reports whether a holder in this process handles the queue of key.
func (ws *watches) held(key string) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.holders[key] > 0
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
