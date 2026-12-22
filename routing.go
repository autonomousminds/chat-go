package chat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	again "github.com/autonomousminds/chat-go/internal/insist"
	"github.com/autonomousminds/chat-go/internal/once"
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
	// placed reports that it has its place among the messages of its thread:
	// it is in the queue, or its handlers are about to run.
	placed bool
	// copies is how many times it may be in the queue, because the state store
	// failed to say.
	copies int
	// maxQueue is the most messages that the queue may hold with it. Trying
	// again does not change that.
	maxQueue int
}

// place marks the message as placed and lets the next one go on.
func (d *delivery) place() {
	d.placed = true
	d.arrival.settle()
}

// route handles one incoming message, which is not the bot's own and not a
// duplicate, synchronously.
func (c *Chat) route(ctx context.Context, a Adapter, threadID string, m *Message, d *delivery) error {
	defer d.arrival.settle()
	d.arrival.wait(ctx, arrivalTimeout)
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
		return c.handleConcurrent(ctx, a, threadID, m, d)
	case s.queued():
		return (&threadQueue{c: c, a: a, strategy: s, key: lockKey}).handle(ctx, m, d)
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
	first, err := once.Record(ctx, c.state, "dedupe:"+adapterName(a)+":"+kind+":"+deliveryID, c.cfg.DedupeTTL, c.reporting(ctx))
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
		first, err = once.Record(ctx, c.state, "dedupe:"+channelID+":"+m.ID, c.cfg.DedupeTTL, c.reporting(ctx))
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

// reporting returns a function that hands the errors of tries that are made
// again to the application.
func (c *Chat) reporting(ctx context.Context) func(err error) {
	return func(err error) { c.reportError(ctx, fmt.Errorf("chat: %w", err)) }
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

func (c *Chat) handleDrop(ctx context.Context, a Adapter, threadID, lockKey string, m *Message, d *delivery) error {
	lock, unsure, err := c.acquireLock(ctx, a, lockKey)
	if err != nil {
		return fmt.Errorf("chat: locking %s: %w", lockKey, err)
	}
	if lock == nil && c.cfg.OnLockConflict != nil && c.cfg.OnLockConflict(ctx, threadID, m) == ForceLock {
		if err := insistOn(ctx, c, func() error { return c.state.ForceReleaseLock(ctx, lockKey) }); err != nil {
			return err
		}
		if lock, unsure, err = c.acquireLock(ctx, a, lockKey); err != nil {
			return err
		}
	}
	if lock == nil && unsure {
		d.arrival.settle()
		if lock, err = c.awaitLock(ctx, lockKey); err != nil {
			return fmt.Errorf("chat: locking %s: %w", lockKey, err)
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

// awaitLock takes the lock on lockKey when its holder may be nobody: a call to
// the state store failed, and may have taken the lock all the same. That lock
// lapses after lockTTL. awaitLock returns nil if the lock is taken even then.
func (c *Chat) awaitLock(ctx context.Context, lockKey string) (*Lock, error) {
	for deadline := time.Now().Add(lockTTL); ; {
		if err := sleep(ctx, watchPeriod); err != nil {
			return nil, err
		}
		lock, err := c.state.AcquireLock(ctx, lockKey, lockTTL)
		if lock != nil || !time.Now().Before(deadline) {
			return lock, err
		}
		if err != nil {
			c.reportError(ctx, fmt.Errorf("chat: trying the state store again: %w", err))
		}
	}
}

// acquireLock takes the lock on lockKey in a "chat.acquireLock" span. When the
// lock is taken, unsure tells that this may be due to a call that failed.
func (c *Chat) acquireLock(ctx context.Context, a Adapter, lockKey string) (lock *Lock, unsure bool, err error) {
	err = c.trace(ctx, "chat.acquireLock", platformAttrs(a), func(ctx context.Context) error {
		var err error
		lock, err = insist(ctx, c, func() (*Lock, error) {
			lock, err := c.state.AcquireLock(ctx, lockKey, lockTTL)
			unsure = unsure || err != nil
			return lock, err
		})
		return err
	}, func(err error) []slog.Attr {
		if err != nil {
			return nil
		}
		return []slog.Attr{slog.Bool(AttrLockAcquire, lock != nil)}
	})
	return lock, unsure, err
}

func (c *Chat) handleConcurrent(ctx context.Context, a Adapter, threadID string, m *Message, d *delivery) error {
	limit := c.cfg.Concurrency.MaxConcurrent
	if limit == 0 {
		d.arrival.settle()
		return c.dispatch(ctx, a, threadID, m, nil)
	}
	ready, release := c.joinSlot(threadID, limit)
	defer release()
	d.arrival.settle()
	select {
	case <-ready:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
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
	subscribed, err := insist(ctx, c, func() (bool, error) { return c.state.IsSubscribed(ctx, threadID) })
	if err != nil && errors.Is(context.Cause(ctx), ErrTurnAborted) {
		return false, ctx.Err() // and not errNotStarted, or it would start again
	}
	if err != nil {
		return false, fmt.Errorf("%w: checking subscription of %s: %w", errNotStarted, threadID, err)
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

// errNotStarted is the error of a turn that failed before any handler ran, so
// it can be tried again.
var errNotStarted = errors.New("chat: turn not started")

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

// insist makes a call to the state store that an event depends on. The
// platform does not send the event again, so a call that fails is made again,
// twice, before insist gives up and returns the error.
func insist[T any](ctx context.Context, c *Chat, call func() (T, error)) (T, error) {
	return again.On(ctx, func(err error) {
		c.reportError(ctx, fmt.Errorf("chat: trying the state store again: %w", err))
	}, call)
}

// insistOn is insist for a call that returns nothing but an error.
func insistOn(ctx context.Context, c *Chat, call func() error) error {
	_, err := insist(ctx, c, func() (struct{}, error) { return struct{}{}, call() })
	return err
}

// sleep waits for d, or returns the cause of ctx's end if that comes first.
func sleep(ctx context.Context, d time.Duration) error {
	if pause.For(ctx, d) != nil {
		return context.Cause(ctx)
	}
	return nil
}
