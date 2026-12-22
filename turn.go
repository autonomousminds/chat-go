package chat

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// A turn is one run of the message handlers. Its context is cancelled by
// AbortTurn, here or in another process.
type turn struct {
	id       string
	threadID string
	ctx      context.Context
	cancel   context.CancelCauseFunc
}

func (c *Chat) startTurn(ctx context.Context, threadID string) *turn {
	ctx, cancel := context.WithCancelCause(ctx)
	t := &turn{id: rand.Text(), threadID: threadID, ctx: ctx, cancel: cancel}
	c.turnsMu.Lock()
	defer c.turnsMu.Unlock()
	if c.turns[threadID] == nil {
		c.turns[threadID] = make(map[*turn]struct{})
	}
	c.turns[threadID][t] = struct{}{}
	return t
}

func (c *Chat) endTurn(t *turn) {
	t.cancel(context.Canceled)
	c.turnsMu.Lock()
	defer c.turnsMu.Unlock()
	delete(c.turns[t.threadID], t)
	if len(c.turns[t.threadID]) == 0 {
		delete(c.turns, t.threadID)
	}
}

// watchAbort polls the state store for an abort of t from another process.
func (c *Chat) watchAbort(ctx context.Context, t *turn) {
	tick := time.NewTicker(abortPollPeriod)
	defer tick.Stop()
	want := mustJSON(t.id)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		v, err := c.state.Get(ctx, abortTurnKey(t.threadID))
		if err != nil {
			if ctx.Err() == nil {
				c.log.WarnContext(ctx, "chat: could not poll turn cancellation", "thread", t.threadID, "error", err)
			}
			continue
		}
		if string(v) == string(want) {
			t.cancel(ErrTurnAborted)
			return
		}
	}
}

func (c *Chat) clearTurnMarkers(t *turn) {
	ctx := context.WithoutCancel(t.ctx)
	want := string(mustJSON(t.id))
	for _, key := range []string{activeTurnKey(t.threadID), abortTurnKey(t.threadID)} {
		v, err := c.state.Get(ctx, key)
		if err == nil && string(v) == want {
			err = c.state.Delete(ctx, key)
		}
		if err != nil {
			c.log.WarnContext(ctx, "chat: could not clear turn state", "key", key, "error", err)
		}
	}
}

// heartbeat keeps a lock alive while a handler runs.
type heartbeat struct {
	stop     chan struct{}
	done     chan struct{}
	lostFlag chan struct{}
	until    time.Time    // when the lock lapses unless extended; beat's
	turn     atomic.Int64 // when the running handler started, in Unix nanoseconds
}

// startTurn restarts the clock of Concurrency.MaxLockLifetime, which limits
// each handler and not a busy thread's whole queue.
func (h *heartbeat) startTurn() { h.turn.Store(time.Now().UnixNano()) }

func (h *heartbeat) lost() bool {
	select {
	case <-h.lostFlag:
		return true
	default:
		return false
	}
}

// withLock runs fn while extending lock, and releases it afterwards.
func (c *Chat) withLock(ctx context.Context, lock *Lock, fn func(*heartbeat) error) (err error) {
	hb := &heartbeat{stop: make(chan struct{}), done: make(chan struct{}), lostFlag: make(chan struct{}), until: lock.ExpiresAt}
	hb.startTurn()
	go c.beat(ctx, lock, hb)
	defer func() {
		close(hb.stop)
		<-hb.done
		if rerr := c.state.ReleaseLock(context.WithoutCancel(ctx), lock); rerr != nil {
			err = errors.Join(err, fmt.Errorf("chat: releasing lock %s: %w", lock.ID, rerr))
		}
	}()
	return fn(hb)
}

func (c *Chat) beat(ctx context.Context, lock *Lock, hb *heartbeat) {
	defer close(hb.done)
	tick := time.NewTicker(lockTTL / 3)
	defer tick.Stop()
	for {
		select {
		case <-hb.stop:
			return
		case <-tick.C:
		}
		if time.Since(time.Unix(0, hb.turn.Load())) >= c.cfg.Concurrency.MaxLockLifetime {
			c.log.WarnContext(ctx, "chat: handler outlived MaxLockLifetime; its lock will lapse", "lock", lock.ID)
			select {
			case <-hb.stop:
			case <-time.After(time.Until(hb.until)):
				close(hb.lostFlag)
			}
			return
		}
		ok, err := c.state.ExtendLock(context.WithoutCancel(ctx), lock, lockTTL)
		switch {
		case err == nil && ok:
			hb.until = time.Now().Add(lockTTL)
		case err == nil:
			c.log.WarnContext(ctx, "chat: lost the lock while a handler was running", "lock", lock.ID)
			close(hb.lostFlag)
			return
		case time.Now().After(hb.until):
			c.log.WarnContext(ctx, "chat: lock lapsed while the state store was unreachable", "lock", lock.ID, "error", err)
			close(hb.lostFlag)
			return
		default:
			c.log.WarnContext(ctx, "chat: lock heartbeat failed", "lock", lock.ID, "error", err)
		}
	}
}

// slot limits concurrent handlers per thread.
type slot struct {
	sem chan struct{}
	n   int // users, to delete the slot when idle
}

func (c *Chat) acquireSlot(ctx context.Context, key string, limit int) (release func(), err error) {
	c.turnsMu.Lock()
	s := c.slots[key]
	if s == nil {
		s = &slot{sem: make(chan struct{}, limit)}
		c.slots[key] = s
	}
	s.n++
	c.turnsMu.Unlock()
	done := func() {
		c.turnsMu.Lock()
		defer c.turnsMu.Unlock()
		if s.n--; s.n == 0 {
			delete(c.slots, key)
		}
	}
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem; done() }, nil
	case <-ctx.Done():
		done()
		return nil, context.Cause(ctx)
	}
}

func (c *Chat) recordHistory(ctx context.Context, a Adapter, threadID string, m *Message) error {
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return err
	}
	if err := appendHistory(ctx, c.state, threadID, m); err != nil {
		return err
	}
	if channelID != threadID {
		return appendHistory(ctx, c.state, channelID, m)
	}
	return nil
}
