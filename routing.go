package chat

import (
	"bytes"
	"crypto/rand"

	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/autonomousminds/chat-go/internal/pause"
)

// messageSpan is the span of handling one incoming message, of which d
// tells what became.
func (c *Chat) messageSpan(a Adapter, d *delivery) spanOf {
	return spanOf{
		name:  "chat.processMessage",
		attrs: append(platformAttrs(a), slog.String(AttrEvent, "message"), slog.String(AttrConcurrency, string(c.strategy(a)))),
		describe: func(err error) []slog.Attr {
			if d.dropped || errors.Is(err, ErrLocked) {
				return []slog.Attr{slog.String(AttrOutcome, "dropped")}
			}
			return nil
		},
	}
}

// delivery is what became of one incoming message.
type delivery struct {
	// dropped reports that the concurrency strategy turned it away.
	dropped bool
	// arrival is its place among the messages of its channel.
	arrival *arrival
}

// route handles one incoming message, which is not the bot's own and not a
// duplicate, synchronously.
func (c *Chat) route(ctx context.Context, a Adapter, threadID string, m *Message, d *delivery) error {
	defer d.arrival.settle()
	d.arrival.wait(ctx)
	traits := c.traits(a)
	if traits.PersistThreadHistory {
		if err := c.recordHistory(ctx, a, threadID, m); err != nil {
			// The platform does not send m again, so it must still be answered.
			c.reportError(ctx, err)
		}
	}
	lockKey, err := c.lockKey(ctx, a, threadID, traits)
	if err != nil {
		return err
	}
	switch s := c.strategy(a); {
	case s == Concurrent:
		d.arrival.settle()
		return c.handleConcurrent(ctx, a, threadID, m)
	case s.queued():
		return c.handleQueued(ctx, a, threadID, lockKey, m, s, d)
	default:
		return c.handleDrop(ctx, a, threadID, lockKey, m, d)
	}
}

// isNewEvent records the delivery of an event other than a message and
// reports whether it is the first. An event without an ID is always new.
func (c *Chat) isNewEvent(ctx context.Context, a Adapter, kind, deliveryID string) (bool, error) {
	if deliveryID == "" {
		return true, nil
	}
	first, err := c.recordOnce(ctx, "dedupe:"+adapterName(a)+":"+kind+":"+deliveryID)
	if err != nil {
		return false, fmt.Errorf("chat: deduplicating %s %s: %w", kind, deliveryID, err)
	}
	return first, nil
}

// isNewMessage records m as delivered and reports whether this is the first
// time. On some platforms (Slack, Teams) an ID is unique in its channel only;
// the thread does not count, as two events of one message may name it differently.
func (c *Chat) isNewMessage(ctx context.Context, a Adapter, threadID string, m *Message) (bool, error) {
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return false, err
	}
	var first bool
	err = c.trace(ctx, "chat.deduplicate", platformAttrs(a), func(ctx context.Context) error {
		var err error
		first, err = c.recordOnce(ctx, "dedupe:"+channelID+":"+m.ID)
		return err
	}, func(err error) []slog.Attr {
		if err != nil {
			return nil
		}
		return []slog.Attr{slog.Bool(AttrDuplicate, !first)}
	})
	if err != nil {
		return false, fmt.Errorf("chat: deduplicating message %s: %w", m.ID, err)
	}
	if !first {
		c.log.DebugContext(ctx, "chat: skipping duplicate message", "adapter", a.Name(), "message", m.ID)
	}
	return first, nil
}

// recordOnce writes key, which expires after Config.DedupeTTL, and reports
// whether it was absent.
//
// A write can fail after the store has made it, when the connection drops or
// the store answers too late. The event would then count as handled on the
// platform's next try, so recordOnce looks whether the key is its own.
func (c *Chat) recordOnce(ctx context.Context, key string) (bool, error) {
	own := mustJSON(rand.Text())
	first, err := c.state.SetIfNotExists(ctx, key, own, c.cfg.DedupeTTL)
	if err == nil {
		return first, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), confirmTimeout)
	defer cancel()
	if written, rerr := c.state.Get(ctx, key); rerr == nil && bytes.Equal(written, own) {
		return true, nil
	}
	return false, err
}

// confirmTimeout is how long recordOnce looks for what it wrote.
const confirmTimeout = 5 * time.Second

func (c *Chat) lockKey(ctx context.Context, a Adapter, threadID string, traits Traits) (string, error) {
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return "", err
	}
	scope := traits.LockScope
	if c.cfg.LockScope != nil {
		if scope, err = c.cfg.LockScope(ctx, a, threadID, channelID, c.isDM(a, threadID)); err != nil {
			return "", err
		}
	}
	if scope == LockChannel {
		return channelID, nil
	}
	return threadID, nil
}

func (c *Chat) handleDrop(ctx context.Context, a Adapter, threadID, lockKey string, m *Message, d *delivery) error {
	lock, err := c.acquireLock(ctx, a, lockKey)
	if err != nil {
		return fmt.Errorf("chat: locking %s: %w", lockKey, err)
	}
	if lock == nil && c.cfg.OnLockConflict != nil && c.cfg.OnLockConflict(ctx, threadID, m) == ForceLock {
		if err := c.state.ForceReleaseLock(ctx, lockKey); err != nil {
			return err
		}
		if lock, err = c.acquireLock(ctx, a, lockKey); err != nil {
			return err
		}
	}
	if lock == nil {
		c.record(ctx, TelemetryEvent{Type: EventMessageDropped, Platform: a.Name(), Strategy: Drop, Reason: "lock_conflict"})
		return fmt.Errorf("%w: %s", ErrLocked, threadID)
	}
	d.arrival.settle()
	return c.withLock(ctx, lock, func(hb *heartbeat) error {
		return c.dispatchLocked(ctx, hb, a, threadID, m, nil)
	})
}

func (c *Chat) handleQueued(ctx context.Context, a Adapter, threadID, lockKey string, m *Message, s Strategy, d *delivery) error {
	cc := c.cfg.Concurrency
	started := time.Now()
	lock, err := c.acquireLock(ctx, a, lockKey)
	if err != nil {
		return fmt.Errorf("chat: locking %s: %w", lockKey, err)
	}
	if lock == nil {
		if s != Debounce && cc.DropNewestWhenFull {
			depth, err := c.state.QueueDepth(ctx, lockKey)
			if err != nil {
				return err
			}
			if depth >= cc.MaxQueueSize {
				c.log.DebugContext(ctx, "chat: queue full, dropping message", "thread", threadID, "message", m.ID)
				d.dropped = true
				c.record(ctx, TelemetryEvent{Type: EventMessageDropped, Platform: a.Name(), Strategy: s, Reason: "queue_full"})
				return nil
			}
		}
		if err := c.enqueue(ctx, a, s, lockKey, m, time.Now(), cc.MaxQueueSize); err != nil {
			return err
		}
		d.arrival.settle()
		// The holder may have found the queue empty and let go between our
		// failed attempt and the enqueue. Take the lock again so the queue
		// never sits unlocked with nobody to drain it.
		if lock, err = c.acquireLock(ctx, a, lockKey); err != nil || lock == nil {
			return err
		}
		return c.withQueue(ctx, a, s, lock, func(hb *heartbeat) error {
			return c.drain(ctx, hb, a, s, lockKey)
		})
	}
	d.arrival.settle()
	return c.withQueue(ctx, a, s, lock, func(hb *heartbeat) error {
		return c.startQueue(ctx, hb, a, s, lockKey, m, started)
	})
}

// startQueue handles m, the first message of a new lock holder, and the
// messages queued around it. Messages that an earlier holder left behind, such
// as one that Shutdown stopped, go before m. Those that came in since started,
// a time before the lock was taken, go after it.
func (c *Chat) startQueue(ctx context.Context, hb *heartbeat, a Adapter, s Strategy, lockKey string, m *Message, started time.Time) error {
	if s != Queue {
		// All messages wait in the store, where they survive a crash. A limit
		// here would drop the ones left behind, which this holder is about to
		// handle.
		if err := c.enqueue(ctx, a, s, lockKey, m, started, math.MaxInt32); err != nil {
			return err
		}
		first := &QueueEntry{Message: m, EnqueuedAt: started}
		if s == Debounce {
			return c.debounceLoop(ctx, hb, a, lockKey, first)
		}
		if err := sleep(ctx, c.cfg.Concurrency.Debounce); err != nil {
			return err
		}
		return c.drainQueue(ctx, hb, a, lockKey, nil, first)
	}
	queued, err := c.dequeueEntries(ctx, a, lockKey, false)
	if err != nil {
		c.reportError(ctx, err) // m can still be handled
	}
	i := queuedSince(queued, started)
	left, since := messagesOf(queued[:i]), queued[i:]
	// The messages left behind have a turn of their own, as they would have
	// had before m came in.
	if c.dispatchBatch(ctx, hb, a, left); len(hb.unhandled) > 0 || hb.lost() {
		hb.unhandled = append(append(hb.unhandled, m), messagesOf(since)...)
		return nil
	}
	if c.dispatchBatch(ctx, hb, a, []*Message{m}); len(hb.unhandled) > 0 {
		hb.unhandled = append(hb.unhandled, messagesOf(since)...)
		return nil
	}
	// Those that came in since waited for m's turn, like any in the queue.
	since = slices.DeleteFunc(since, func(e *QueueEntry) bool { return c.expired(ctx, e, false) })
	return c.drainQueue(ctx, hb, a, lockKey, messagesOf(since), nil)
}

// withQueue is withLock for a lock whose queue fn empties. A message that is
// queued after fn has found the queue empty, but before the lock is free,
// has nobody to handle it, so withQueue looks again once the lock is free.
// It also takes the lock again for messages that fn could not handle before
// it lost the lock.
func (c *Chat) withQueue(ctx context.Context, a Adapter, s Strategy, lock *Lock, fn func(*heartbeat) error) error {
	lockKey := lock.ID
	drain := func(hb *heartbeat) error { return c.drain(ctx, hb, a, s, lockKey) }
	for {
		var left []*Message
		err := c.withLock(ctx, lock, func(hb *heartbeat) error {
			err := fn(hb)
			left = hb.unhandled
			if ctx.Err() != nil && len(left) > 0 && !hb.lost() {
				// Before the next holder can look at the queue.
				err = errors.Join(err, context.Cause(ctx), c.requeue(ctx, lockKey, left))
				left = nil
			}
			return err
		})
		if len(left) > 0 {
			if err != nil {
				c.reportError(ctx, err)
			}
			if lock, err = c.relock(ctx, a, lockKey, left); lock == nil {
				return err
			}
			fn = func(hb *heartbeat) error {
				if c.dispatchBatch(ctx, hb, a, left); len(hb.unhandled) > 0 {
					return nil
				}
				return drain(hb)
			}
			continue
		}
		if err != nil {
			return err
		}
		depth, err := c.state.QueueDepth(ctx, lockKey)
		if err != nil || depth == 0 {
			return err
		}
		if lock, err = c.acquireLock(ctx, a, lockKey); err != nil || lock == nil {
			return err // a new holder handles the queue
		}
		fn = drain
	}
}

// relock takes the lock on lockKey again to handle the messages left over
// when it was lost. When it returns no lock it has dealt with them itself: it
// puts them back in the queue when Shutdown has cancelled ctx, and handles
// them without the lock when the state store fails.
func (c *Chat) relock(ctx context.Context, a Adapter, lockKey string, left []*Message) (*Lock, error) {
	lock, err := c.waitForLock(ctx, lockKey)
	if ctx.Err() != nil {
		err = errors.Join(context.Cause(ctx), c.requeue(ctx, lockKey, left))
		if lock != nil { // it came just before the end
			err = errors.Join(err, c.state.ReleaseLock(context.WithoutCancel(ctx), lock))
		}
		return nil, err
	}
	if err != nil {
		// Better answered without the lock than not at all.
		hb := unlocked()
		c.dispatchBatch(ctx, hb, a, left)
		err = fmt.Errorf("chat: locking %s again: %w", lockKey, err)
		if len(hb.unhandled) > 0 {
			err = errors.Join(err, c.requeue(ctx, lockKey, hb.unhandled))
		}
		return nil, err
	}
	return lock, nil
}

// requeue puts messages back at the front of the queue when Shutdown has
// cancelled ctx, for another process or the next start to handle.
func (c *Chat) requeue(ctx context.Context, lockKey string, messages []*Message) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	now := time.Now()
	// A message that is asking for the lock came in later, though perhaps
	// before now. By this time the next holder tells which goes first.
	came := now.Add(-min(5*time.Second, c.cfg.Concurrency.QueueEntryTTL/2))
	entries := make([]QueueEntry, len(messages))
	for i, m := range messages {
		entries[i] = QueueEntry{Message: m, EnqueuedAt: came, ExpiresAt: now.Add(c.cfg.Concurrency.QueueEntryTTL + c.cfg.Concurrency.Debounce)}
	}
	if s, ok := c.state.(QueueRestorer); ok {
		if err := s.RestoreQueue(ctx, lockKey, entries); err != nil {
			return fmt.Errorf("chat: queueing %d messages again: %w", len(messages), err)
		}
		return nil
	}
	return c.requeueLast(ctx, lockKey, entries)
}

// requeueLast puts entries at the end of the queue, behind those that were
// queued meanwhile: taking these out to restore the order could lose them if
// the store is slow. So a thread's handler may get the older message as the
// newest, with the newer one in Thread.Skipped.
func (c *Chat) requeueLast(ctx context.Context, lockKey string, entries []QueueEntry) error {
	depth, err := c.state.QueueDepth(ctx, lockKey)
	errs := []error{err}
	for _, e := range entries {
		if _, err := c.state.Enqueue(ctx, lockKey, e, max(c.cfg.Concurrency.MaxQueueSize, depth)+len(entries)); err != nil {
			errs = append(errs, fmt.Errorf("chat: queueing message %s again: %w", e.Message.ID, err))
		}
	}
	return errors.Join(errs...)
}

// waitForLock takes the lock on lockKey as soon as it is free.
func (c *Chat) waitForLock(ctx context.Context, lockKey string) (*Lock, error) {
	for {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		lock, err := c.state.AcquireLock(ctx, lockKey, lockTTL)
		if err != nil || lock != nil {
			return lock, err
		}
		if err := sleep(ctx, time.Second); err != nil {
			return nil, err
		}
	}
}

// drain handles the messages in the queue the way s does.
func (c *Chat) drain(ctx context.Context, hb *heartbeat, a Adapter, s Strategy, lockKey string) error {
	if s == Debounce {
		return c.debounceLoop(ctx, hb, a, lockKey, nil)
	}
	return c.drainQueue(ctx, hb, a, lockKey, nil, nil)
}

// acquireLock takes the lock on lockKey in a "chat.acquireLock" span.
func (c *Chat) acquireLock(ctx context.Context, a Adapter, lockKey string) (*Lock, error) {
	var lock *Lock
	err := c.trace(ctx, "chat.acquireLock", platformAttrs(a), func(ctx context.Context) error {
		var err error
		lock, err = c.state.AcquireLock(ctx, lockKey, lockTTL)
		return err
	}, func(err error) []slog.Attr {
		if err != nil {
			return nil
		}
		return []slog.Attr{slog.Bool(AttrLockAcquire, lock != nil)}
	})
	return lock, err
}

// enqueue puts m, which came in at the time at, at the end of the queue.
func (c *Chat) enqueue(ctx context.Context, a Adapter, s Strategy, lockKey string, m *Message, at time.Time, maxSize int) error {
	ttl := c.cfg.Concurrency.QueueEntryTTL
	if s != Queue {
		// The wait itself must not make a message stale. dequeueAll takes
		// this off again for a message that had no wait.
		ttl += c.cfg.Concurrency.Debounce
	}
	depth, err := c.state.Enqueue(ctx, lockKey, QueueEntry{Message: m, EnqueuedAt: at, ExpiresAt: time.Now().Add(ttl)}, maxSize)
	if err != nil {
		return err
	}
	c.record(ctx, TelemetryEvent{Type: EventMessageEnqueued, Platform: a.Name(), Strategy: s, Depth: depth})
	return nil
}

// drainQueue handles queued messages until the queue is empty, a batch at a
// time. The first batch starts with the messages in batch, which are already
// out of the queue. First is the entry of the message that began the wait of
// Burst, or nil when there was no wait.
func (c *Chat) drainQueue(ctx context.Context, hb *heartbeat, a Adapter, lockKey string, batch []*Message, first *QueueEntry) error {
	for !hb.lost() {
		pending, err := c.dequeueAll(ctx, a, lockKey, first, first != nil)
		if err != nil {
			if len(batch) == 0 {
				return err
			}
			c.reportError(ctx, err)
		}
		if batch = append(batch, pending...); len(batch) == 0 {
			return nil
		}
		if c.dispatchBatch(ctx, hb, a, batch); len(hb.unhandled) > 0 {
			return nil
		}
		batch, first = nil, nil
	}
	hb.unhandled = batch
	c.log.WarnContext(ctx, "chat: stopped draining the queue after losing the lock", "lock", lockKey)
	return nil
}

// debounceLoop handles queued messages until the queue is empty, waiting for
// the debounce period before each batch. First is the entry of the message that
// began the wait, or nil when there is none.
func (c *Chat) debounceLoop(ctx context.Context, hb *heartbeat, a Adapter, lockKey string, first *QueueEntry) error {
	var batch []*Message
	for {
		if err := sleep(ctx, c.cfg.Concurrency.Debounce); err != nil {
			hb.unhandled = batch
			return err
		}
		if hb.lost() {
			hb.unhandled = batch
			c.log.WarnContext(ctx, "chat: stopped debouncing after losing the lock", "lock", lockKey)
			return nil
		}
		pending, err := c.dequeueAll(ctx, a, lockKey, first, true)
		if err != nil {
			if len(batch) == 0 {
				return err
			}
			c.reportError(ctx, err)
		}
		if len(pending) > 0 {
			batch = append(batch, pending...)
			depth, err := c.state.QueueDepth(ctx, lockKey)
			if err != nil {
				c.reportError(ctx, err)
			}
			if depth > 0 {
				continue // more arrived while dequeueing: keep waiting
			}
		}
		if len(batch) == 0 {
			return nil
		}
		c.dispatchBatch(ctx, hb, a, batch)
		batch = nil
		if hb.lost() || len(hb.unhandled) > 0 {
			return nil // without another wait, so that withQueue can go on
		}
	}
}

// dispatchBatch runs a turn for each thread that has messages in batch,
// which is not empty: the thread's newest message, with its others as
// Skipped. Under LockChannel a queue holds the messages of several threads;
// if one thread's turn outlives the lock, it leaves the others' messages in
// hb.unhandled. When ctx ends it leaves all that have not had their turn.
func (c *Chat) dispatchBatch(ctx context.Context, hb *heartbeat, a Adapter, batch []*Message) {
	for len(batch) > 0 {
		if ctx.Err() != nil {
			// A handler would fail at once, and nobody would answer.
			hb.unhandled = batch
			return
		}
		newest := slices.IndexFunc(batch, func(m *Message) bool {
			all := sameThread(batch, m.ThreadID)
			return m == all[len(all)-1]
		})
		m := batch[newest]
		if err := c.dispatchLocked(ctx, hb, a, m.ThreadID, m, sameThread(batch[:newest], m.ThreadID)); err != nil {
			c.reportError(ctx, err)
		}
		batch = slices.DeleteFunc(batch, func(o *Message) bool { return o.ThreadID == m.ThreadID })
		if len(batch) > 0 && hb.lost() {
			hb.unhandled = batch
			return
		}
	}
}

// dequeueAll empties the queue and returns its unexpired messages, oldest
// first. What it took is no longer in the queue, so when the store fails
// part-way it reports the error and returns the messages it has. First, if
// not nil, is the entry of the lock holder's own message: others may have been
// queued between taking the lock and queueing it, and those go after it.
// Waited says whether the messages had the wait of Debounce or Burst, which
// their time to live does not count.
func (c *Chat) dequeueAll(ctx context.Context, a Adapter, lockKey string, first *QueueEntry, waited bool) ([]*Message, error) {
	entries, err := c.dequeueEntries(ctx, a, lockKey, waited)
	if first != nil {
		own := slices.IndexFunc(entries, func(e *QueueEntry) bool {
			return e.Message.ID == first.Message.ID && e.EnqueuedAt.UnixMilli() == first.EnqueuedAt.UnixMilli()
		})
		if i := queuedSince(entries, first.EnqueuedAt); i < own {
			e := entries[own]
			entries = slices.Insert(slices.Delete(entries, own, own+1), i, e)
		}
	}
	return messagesOf(entries), err
}

// dequeueEntries is dequeueAll with the time each message was queued.
func (c *Chat) dequeueEntries(ctx context.Context, a Adapter, lockKey string, waited bool) ([]*QueueEntry, error) {
	var out []*QueueEntry
	for {
		e, err := c.state.Dequeue(ctx, lockKey)
		if err != nil {
			err = fmt.Errorf("chat: dequeueing %s: %w", lockKey, err)
			if len(out) == 0 {
				return nil, err
			}
			c.reportError(ctx, err)
			return out, nil
		}
		if e == nil {
			return out, nil
		}
		if e.Message == nil {
			continue
		}
		if c.expired(ctx, e, waited) {
			continue
		}
		e.Message = c.rehydrate(a, e.Message)
		out = append(out, e)
	}
}

// expired reports whether e has waited too long to be handled, and logs it.
func (c *Chat) expired(ctx context.Context, e *QueueEntry, waited bool) bool {
	now := time.Now()
	if !now.After(e.ExpiresAt) && (waited || now.Sub(e.EnqueuedAt) <= c.cfg.Concurrency.QueueEntryTTL) {
		return false
	}
	c.log.InfoContext(ctx, "chat: queued message expired", "thread", e.Message.ThreadID, "message", e.Message.ID)
	return true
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

func (c *Chat) handleConcurrent(ctx context.Context, a Adapter, threadID string, m *Message) error {
	limit := c.cfg.Concurrency.MaxConcurrent
	if limit == 0 {
		return c.dispatch(ctx, a, threadID, m, nil)
	}
	release, err := c.acquireSlot(ctx, threadID, limit)
	if err != nil {
		return err
	}
	defer release()
	return c.dispatch(ctx, a, threadID, m, nil)
}

// dispatchLocked is dispatch under a lock, which it keeps for no longer than
// Concurrency.MaxLockLifetime.
func (c *Chat) dispatchLocked(ctx context.Context, hb *heartbeat, a Adapter, threadID string, m *Message, skipped []*Message) error {
	hb.startTurn()
	defer hb.endTurn()
	// The handlers' panics are errors already. This is for the state store's,
	// which must not keep the messages behind this one from being handled.
	return guard(ctx, func(ctx context.Context) error {
		return c.dispatch(ctx, a, threadID, m, skipped)
	})
}

// dispatch runs the message handlers for one turn, with a context that
// AbortTurn can cancel. A handler that panics fails its own turn only: the
// messages queued behind it are still handled.
func (c *Chat) dispatch(ctx context.Context, a Adapter, threadID string, m *Message, skipped []*Message) error {
	t := c.startTurn(ctx, threadID)
	defer c.endTurn(t)
	ctx = context.WithValue(t.ctx, messageKey{}, m)

	cancellable := c.traits(a).TurnCancellation
	if cancellable {
		if err := c.publishTurn(ctx, t); err != nil {
			c.log.WarnContext(ctx, "chat: other processes cannot abort this turn", "thread", threadID, "error", err)
		} else {
			go c.watchAbort(ctx, t)
		}
		defer c.unpublishTurn(t)
	}

	matched := false
	err := guard(ctx, func(ctx context.Context) error {
		var err error
		matched, err = c.runTurn(ctx, a, threadID, m, skipped)
		return err
	})
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), ErrTurnAborted) {
		// Let the caller tell a turn that was stopped from one that failed.
		err = fmt.Errorf("%w: %w", ErrTurnAborted, err)
	}
	if matched || err != nil {
		outcome := "success"
		if err != nil {
			outcome = "error"
		}
		c.record(ctx, TelemetryEvent{Type: EventMessageProcessed, Platform: a.Name(), Strategy: c.strategy(a), Outcome: outcome})
	}
	return err
}

// runTurn runs the handlers that match m and reports whether any did.
func (c *Chat) runTurn(ctx context.Context, a Adapter, threadID string, m *Message, skipped []*Message) (bool, error) {
	hasMention := c.flagMention(a, m)
	for _, s := range skipped {
		hasMention = c.flagMention(a, s) || hasMention
	}
	subscribed, err := c.state.IsSubscribed(ctx, threadID)
	if err != nil {
		return false, fmt.Errorf("chat: checking subscription of %s: %w", threadID, err)
	}
	c.identify(ctx, a, m)
	for _, s := range skipped {
		c.identify(ctx, a, s)
	}
	th := c.newThread(ctx, a, threadID, m)
	th.subscribedContext.Store(subscribed)
	th.skipped = skipped

	c.mu.RLock()
	h := c.handlers
	c.mu.RUnlock()

	if th.isDM && len(h.direct) > 0 {
		return c.runRoutes(ctx, "onDirectMessage", h.direct, th, m)
	}
	if th.isDM {
		m.IsMention = true // whatever is said to the bot alone is for the bot
	}
	switch {
	case subscribed:
		return c.runRoutes(ctx, "onSubscribedMessage", h.subscribed, th, m)
	case m.IsMention || hasMention && len(h.mention) > 0:
		return c.runRoutes(ctx, "onNewMention", h.mention, th, m)
	default:
		return c.runRoutes(ctx, "onNewMessage", h.pattern, th, m)
	}
}

// identify sets m.UserKey with Config.Identity, unless it is set.
func (c *Chat) identify(ctx context.Context, a Adapter, m *Message) {
	if c.cfg.Identity == nil || m.UserKey != "" {
		return
	}
	key, err := c.cfg.Identity(ctx, a.Name(), m)
	if err != nil {
		c.log.WarnContext(ctx, "chat: identity resolver failed", "error", err)
		return
	}
	m.UserKey = key
}

// runRoutes runs the routes that match m, each in a "chat.<kind>" span.
func (c *Chat) runRoutes(ctx context.Context, kind string, routes []*messageRoute, t *Thread, m *Message) (bool, error) {
	matched := false
	for _, r := range routes {
		ok := r.pattern == nil || r.pattern.MatchString(m.Text)
		if ok && r.filter != nil {
			var err error
			if ok, err = r.filter(ctx, t, m); err != nil {
				return matched, err
			}
		}
		if !ok {
			continue
		}
		matched = true
		err := c.trace(ctx, "chat."+kind, platformAttrs(t.adapter), func(ctx context.Context) error {
			return r.handler(ctx, t, m)
		}, nil)
		if err != nil {
			return matched, err
		}
	}
	return matched, nil
}

// flagMention sets m.IsMention from its text unless the adapter decided it.
func (c *Chat) flagMention(a Adapter, m *Message) bool {
	if !m.MentionChecked && !m.IsMention {
		name := a.UserName()
		if name == "" {
			name = c.cfg.UserName
		}
		m.IsMention = mentions(m.Text, name, a.BotUserID())
	}
	return m.IsMention
}

func (c *Chat) isDM(a Adapter, threadID string) bool {
	if d, ok := a.(DMChecker); ok {
		return d.IsDM(threadID)
	}
	return false
}

// rehydrate restores the parts of a queued message that JSON does not
// carry.
func (c *Chat) rehydrate(a Adapter, m *Message) *Message {
	if r, ok := a.(AttachmentRehydrater); ok {
		for i, att := range m.Attachments {
			if att.Fetch == nil {
				m.Attachments[i] = r.RehydrateAttachment(att)
			}
		}
	}
	if r, ok := a.(LinkRehydrater); ok {
		for i, link := range m.Links {
			if link.FetchMessage == nil {
				m.Links[i] = r.RehydrateLink(link)
			}
		}
	}
	if m.ReplyTo != nil {
		m.ReplyTo = c.rehydrate(a, m.ReplyTo)
	}
	return m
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

// sleep waits for d, or returns the cause of ctx's end if that comes first.
func sleep(ctx context.Context, d time.Duration) error {
	if pause.For(ctx, d) != nil {
		return context.Cause(ctx)
	}
	return nil
}
