package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// ProcessMessage implements Host. It deduplicates the message, applies the
// concurrency strategy and runs the matching handlers in the background.
func (c *Chat) ProcessMessage(ctx context.Context, a Adapter, threadID string, m *Message) {
	c.background(ctx, func(ctx context.Context) error {
		return c.processMessage(ctx, a, threadID, m, true)
	})
}

// HandleMessage implements Host. Unlike ProcessMessage it runs the handlers
// in the caller's goroutine, under ctx, and returns their error. It does
// not deduplicate: a request-response platform never redelivers, so a
// message sent again is the user asking again.
func (c *Chat) HandleMessage(ctx context.Context, a Adapter, threadID string, m *Message) error {
	return c.foreground(ctx, func(ctx context.Context) error {
		return c.processMessage(ctx, a, threadID, m, false)
	})
}

func (c *Chat) processMessage(ctx context.Context, a Adapter, threadID string, m *Message, dedupe bool) error {
	var d delivery
	attrs := append(platformAttrs(a), slog.String(AttrEvent, "message"), slog.String(AttrConcurrency, string(c.strategy(a))))
	return c.trace(ctx, "chat.processMessage", attrs,
		func(ctx context.Context) error { return c.route(ctx, a, threadID, m, dedupe, &d) },
		func(err error) []slog.Attr {
			if d.dropped || errors.Is(err, ErrLocked) {
				return []slog.Attr{slog.String(AttrOutcome, "dropped")}
			}
			return nil
		})
}

// delivery is what became of one incoming message.
type delivery struct {
	// dropped reports that the concurrency strategy turned it away.
	dropped bool
}

// route handles one incoming message synchronously.
func (c *Chat) route(ctx context.Context, a Adapter, threadID string, m *Message, dedupe bool, d *delivery) error {
	if m.Author.IsMe {
		return nil
	}
	if dedupe {
		if seen, err := c.seen(ctx, a, m); err != nil || seen {
			return err
		}
	}
	traits := c.traits(a)
	if traits.PersistThreadHistory {
		if err := c.recordHistory(ctx, a, threadID, m); err != nil {
			return err
		}
	}
	lockKey, err := c.lockKey(ctx, a, threadID, traits)
	if err != nil {
		return err
	}
	switch s := c.strategy(a); {
	case s == Concurrent:
		return c.handleConcurrent(ctx, a, threadID, m)
	case s.queued():
		return c.handleQueued(ctx, a, threadID, lockKey, m, s, d)
	default:
		return c.handleDrop(ctx, a, threadID, lockKey, m)
	}
}

// eventSeen records the delivery of an event other than a message and
// reports whether it had been delivered before. An event without an ID is
// always new.
func (c *Chat) eventSeen(ctx context.Context, a Adapter, kind, deliveryID string) (bool, error) {
	if deliveryID == "" {
		return false, nil
	}
	first, err := c.state.SetIfNotExists(ctx, "dedupe:"+adapterName(a)+":"+kind+":"+deliveryID, json.RawMessage("true"), c.cfg.DedupeTTL)
	if err != nil {
		return false, fmt.Errorf("chat: deduplicating %s %s: %w", kind, deliveryID, err)
	}
	return !first, nil
}

// seen records m as delivered and reports whether it had been already.
func (c *Chat) seen(ctx context.Context, a Adapter, m *Message) (bool, error) {
	var first bool
	err := c.trace(ctx, "chat.deduplicate", platformAttrs(a), func(ctx context.Context) error {
		var err error
		first, err = c.state.SetIfNotExists(ctx, "dedupe:"+a.Name()+":"+m.ID, json.RawMessage("true"), c.cfg.DedupeTTL)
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
	return !first, nil
}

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

func (c *Chat) handleDrop(ctx context.Context, a Adapter, threadID, lockKey string, m *Message) error {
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
	return c.withLock(ctx, lock, func(hb *heartbeat) error {
		return c.dispatchLocked(ctx, hb, a, threadID, m, nil)
	})
}

func (c *Chat) handleQueued(ctx context.Context, a Adapter, threadID, lockKey string, m *Message, s Strategy, d *delivery) error {
	cc := c.cfg.Concurrency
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
		if _, err := c.enqueue(ctx, a, s, lockKey, m); err != nil {
			return err
		}
		// The holder may have found the queue empty and let go between our
		// failed attempt and the enqueue. Take the lock again so the queue
		// never sits unlocked with nobody to drain it.
		if lock, err = c.acquireLock(ctx, a, lockKey); err != nil || lock == nil {
			return err
		}
		return c.withLock(ctx, lock, func(hb *heartbeat) error {
			if s == Debounce {
				return c.debounceLoop(ctx, hb, a, lockKey)
			}
			return c.drainQueue(ctx, hb, a, lockKey)
		})
	}
	return c.withLock(ctx, lock, func(hb *heartbeat) error {
		switch s {
		case Debounce:
			if _, err := c.enqueue(ctx, a, s, lockKey, m); err != nil {
				return err
			}
			return c.debounceLoop(ctx, hb, a, lockKey)
		case Burst:
			if _, err := c.enqueue(ctx, a, s, lockKey, m); err != nil {
				return err
			}
			if err := sleep(ctx, cc.Debounce); err != nil {
				return err
			}
			return c.drainQueue(ctx, hb, a, lockKey)
		default:
			if err := c.dispatchLocked(ctx, hb, a, threadID, m, nil); err != nil {
				c.reportError(ctx, err)
			}
			return c.drainQueue(ctx, hb, a, lockKey)
		}
	})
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

func (c *Chat) enqueue(ctx context.Context, a Adapter, s Strategy, lockKey string, m *Message) (int, error) {
	now := time.Now()
	depth, err := c.state.Enqueue(ctx, lockKey, QueueEntry{Message: m, EnqueuedAt: now, ExpiresAt: now.Add(c.cfg.Concurrency.QueueEntryTTL)}, c.cfg.Concurrency.MaxQueueSize)
	if err == nil {
		c.record(ctx, TelemetryEvent{Type: EventMessageEnqueued, Platform: a.Name(), Strategy: s, Depth: depth})
	}
	return depth, err
}

// drainQueue handles queued messages until the queue is empty: each round
// handles the newest message, with the others of its thread as Skipped.
func (c *Chat) drainQueue(ctx context.Context, hb *heartbeat, a Adapter, lockKey string) error {
	for !hb.lost() {
		pending, err := c.dequeueAll(ctx, a, lockKey)
		if err != nil || len(pending) == 0 {
			return err
		}
		latest := pending[len(pending)-1]
		skipped := sameThread(pending[:len(pending)-1], latest.ThreadID)
		if err := c.dispatchLocked(ctx, hb, a, latest.ThreadID, latest, skipped); err != nil {
			c.reportError(ctx, err)
		}
	}
	c.log.WarnContext(ctx, "chat: stopped draining the queue after losing the lock", "lock", lockKey)
	return nil
}

// debounceLoop waits until no message arrives for the debounce period, then
// handles the newest one.
func (c *Chat) debounceLoop(ctx context.Context, hb *heartbeat, a Adapter, lockKey string) error {
	var skipped []*Message
	for {
		if err := sleep(ctx, c.cfg.Concurrency.Debounce); err != nil {
			return err
		}
		if hb.lost() {
			c.log.WarnContext(ctx, "chat: stopped debouncing after losing the lock", "lock", lockKey)
			return nil
		}
		pending, err := c.dequeueAll(ctx, a, lockKey)
		if err != nil || len(pending) == 0 {
			return err
		}
		latest := pending[len(pending)-1]
		skipped = append(skipped, pending[:len(pending)-1]...)
		depth, err := c.state.QueueDepth(ctx, lockKey)
		if err != nil {
			return err
		}
		if depth > 0 {
			// More arrived while dequeueing: keep waiting.
			skipped = append(skipped, latest)
			continue
		}
		if err := c.dispatchLocked(ctx, hb, a, latest.ThreadID, latest, sameThread(skipped, latest.ThreadID)); err != nil {
			c.reportError(ctx, err)
		}
		skipped = nil
	}
}

// dequeueAll empties the queue and returns its unexpired messages, oldest
// first.
func (c *Chat) dequeueAll(ctx context.Context, a Adapter, lockKey string) ([]*Message, error) {
	var out []*Message
	for {
		e, err := c.state.Dequeue(ctx, lockKey)
		if err != nil {
			return nil, fmt.Errorf("chat: dequeueing %s: %w", lockKey, err)
		}
		if e == nil {
			return out, nil
		}
		if time.Now().After(e.ExpiresAt) || e.Message == nil {
			continue
		}
		out = append(out, c.rehydrate(a, e.Message))
	}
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
	return c.dispatch(ctx, a, threadID, m, skipped)
}

// dispatch runs the message handlers for one turn, with a context that
// AbortTurn can cancel. A handler that panics fails its own turn only: the
// messages queued behind it are still handled.
func (c *Chat) dispatch(ctx context.Context, a Adapter, threadID string, m *Message, skipped []*Message) error {
	return guard(ctx, func(ctx context.Context) error {
		return c.runTurn(ctx, a, threadID, m, skipped)
	})
}

func (c *Chat) runTurn(ctx context.Context, a Adapter, threadID string, m *Message, skipped []*Message) error {
	t := c.startTurn(ctx, threadID)
	defer c.endTurn(t)
	ctx = context.WithValue(t.ctx, messageKey{}, m)

	cancellable := c.traits(a).TurnCancellation
	if cancellable {
		if err := c.state.Set(ctx, activeTurnKey(threadID), mustJSON(t.id), activeTurnTTL); err != nil {
			c.log.WarnContext(ctx, "chat: could not publish the active turn", "thread", threadID, "error", err)
		}
		go c.watchAbort(ctx, t)
		defer c.clearTurnMarkers(t)
	}

	hasMention := c.flagMention(a, m)
	for _, s := range skipped {
		hasMention = c.flagMention(a, s) || hasMention
	}
	subscribed, err := c.state.IsSubscribed(ctx, threadID)
	if err != nil {
		return fmt.Errorf("chat: checking subscription of %s: %w", threadID, err)
	}
	if c.cfg.Identity != nil && m.UserKey == "" {
		if key, err := c.cfg.Identity(ctx, a.Name(), m); err != nil {
			c.log.WarnContext(ctx, "chat: identity resolver failed", "error", err)
		} else {
			m.UserKey = key
		}
	}
	th := c.newThread(ctx, a, threadID, m)
	th.subscribedContext = subscribed
	th.skipped = skipped

	c.mu.RLock()
	h := c.handlers
	c.mu.RUnlock()

	isDM := th.isDM
	var matched bool
	switch {
	case isDM && len(h.direct) > 0:
		matched, err = c.runRoutes(ctx, "onDirectMessage", h.direct, th, m)
	case subscribed:
		if isDM {
			m.IsMention = true
		}
		matched, err = c.runRoutes(ctx, "onSubscribedMessage", h.subscribed, th, m)
	case isDM || m.IsMention || (hasMention && len(h.mention) > 0):
		m.IsMention = true
		matched, err = c.runRoutes(ctx, "onNewMention", h.mention, th, m)
	default:
		matched, err = c.runRoutes(ctx, "onNewMessage", h.pattern, th, m)
	}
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

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
