package chat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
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
	started  time.Time
	// aborted is the thread's abort marker from before the turn started.
	aborted string
}

func (c *Chat) startTurn(ctx context.Context, threadID string) *turn {
	ctx, cancel := context.WithCancelCause(ctx)
	t := &turn{id: rand.Text(), threadID: threadID, ctx: ctx, cancel: cancel, started: time.Now()}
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

// publishTurn makes t known to AbortTurn in other processes.
func (c *Chat) publishTurn(ctx context.Context, t *turn) error {
	marker, err := insist(ctx, c, func() (json.RawMessage, error) { return c.state.Get(ctx, abortTurnKey(t.threadID)) })
	if err != nil {
		return err
	}
	t.aborted = string(marker)
	return insistOn(ctx, c, func() error { return c.state.Set(ctx, activeTurnKey(t.threadID), mustJSON(t.id), activeTurnTTL) })
}

// publishAbort leaves the marker that stops the thread's turns in other
// processes. Any new value does; the TypeScript SDK looks for the ID of the
// newest turn.
//
// When the state store fails, the marker comes late, and the next turn may have
// started by then. So the marker of a later try tells when the stop was asked
// for. The TypeScript SDK does not know that kind.
func (c *Chat) publishAbort(ctx context.Context, threadID string) error {
	late := mustJSON(lateAbortPrefix + strconv.FormatInt(time.Now().UnixNano(), 10))
	tried := false
	return insistOn(ctx, c, func() error {
		marker := late
		if !tried {
			tried = true
			var err error
			if marker, err = c.state.Get(ctx, activeTurnKey(threadID)); err != nil {
				return err
			}
			if marker == nil {
				// The newest turn has ended, but an older one may still run.
				marker = mustJSON(rand.Text())
			}
		}
		return c.state.Set(ctx, abortTurnKey(threadID), marker, activeTurnTTL)
	})
}

// lateAbortPrefix begins an abort marker that stops only the turns which
// started before the time after it, in Unix nanoseconds.
const lateAbortPrefix = "before:"

// abortedBy reports whether marker, the thread's abort marker, stops t. The
// marker names the newest turn, but it stops the older ones too.
func (t *turn) abortedBy(marker json.RawMessage) bool {
	if marker == nil || string(marker) == t.aborted {
		return false
	}
	var s string
	if json.Unmarshal(marker, &s) != nil {
		return true
	}
	after, late := strings.CutPrefix(s, lateAbortPrefix)
	if !late {
		return true
	}
	asked, err := strconv.ParseInt(after, 10, 64)
	return err != nil || t.started.UnixNano() <= asked
}

// watchAbort polls the state store for an abort of t from another process.
func (c *Chat) watchAbort(ctx context.Context, t *turn) {
	tick := time.NewTicker(abortPollPeriod)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		var v json.RawMessage
		err := guard(ctx, func(ctx context.Context) (err error) {
			v, err = c.state.Get(ctx, abortTurnKey(t.threadID))
			return err
		})
		if err != nil {
			if ctx.Err() == nil {
				c.log.WarnContext(ctx, "chat: could not poll turn cancellation", "thread", t.threadID, "error", err)
			}
			continue
		}
		if t.abortedBy(v) {
			t.cancel(ErrTurnAborted)
			return
		}
	}
}

// unpublishTurn undoes publishTurn. It leaves the abort marker to expire,
// because older turns in other processes may not have seen it yet.
func (c *Chat) unpublishTurn(t *turn) {
	ctx := context.WithoutCancel(t.ctx)
	key := activeTurnKey(t.threadID)
	v, err := c.state.Get(ctx, key)
	if err == nil && string(v) == string(mustJSON(t.id)) {
		err = c.state.Delete(ctx, key)
	}
	if err != nil {
		c.log.WarnContext(ctx, "chat: could not clear turn state", "key", key, "error", err)
	}
}

// heartbeat keeps a lock alive while a handler runs.
type heartbeat struct {
	stop     chan struct{}
	done     chan struct{}
	lostFlag chan struct{}
	overdue  chan struct{} // has a value when the lock should be extended at once
	until    atomic.Int64  // when the lock lapses unless extended, in Unix nanoseconds
	turn     atomic.Int64  // when the running handler started, or 0 when none is
}

// unlocked returns a heartbeat without a lock, for handlers that run even
// though there is no way to get one.
func unlocked() *heartbeat {
	hb := &heartbeat{}
	hb.until.Store(math.MaxInt64)
	return hb
}

// unlocked reports whether h came from the function unlocked.
func (h *heartbeat) unlocked() bool { return h.lostFlag == nil }

// startTurn restarts the clock of Concurrency.MaxLockLifetime, which limits
// each handler and not a busy thread's whole queue.
func (h *heartbeat) startTurn() {
	h.turn.Store(time.Now().UnixNano())
	if h.left() > lockTTL/2 {
		return
	}
	// The handler before outlived its share, so the lock is about to lapse.
	select {
	case h.overdue <- struct{}{}:
	default:
	}
}

func (h *heartbeat) endTurn() { h.turn.Store(0) }

// left returns how long the lock lasts unless it is extended.
func (h *heartbeat) left() time.Duration { return time.Until(time.Unix(0, h.until.Load())) }

func (h *heartbeat) lost() bool {
	select {
	case <-h.lostFlag:
		return true
	default:
		return h.left() <= 0
	}
}

// withLock runs fn while extending lock, and releases it afterwards.
func (c *Chat) withLock(ctx context.Context, lock *Lock, fn func(*heartbeat) error) (err error) {
	hb := &heartbeat{stop: make(chan struct{}), done: make(chan struct{}), lostFlag: make(chan struct{}), overdue: make(chan struct{}, 1)}
	hb.until.Store(lock.ExpiresAt.UnixNano())
	go c.beat(ctx, lock, hb)
	defer func() {
		close(hb.stop)
		<-hb.done
		// A lock left behind would keep the thread's messages waiting.
		ctx := context.WithoutCancel(ctx)
		if rerr := insistOn(ctx, c, func() error { return c.state.ReleaseLock(ctx, lock) }); rerr != nil {
			err = errors.Join(err, fmt.Errorf("chat: releasing lock %s: %w", lock.ID, rerr))
		}
	}()
	return fn(hb)
}

func (c *Chat) beat(ctx context.Context, lock *Lock, hb *heartbeat) {
	defer close(hb.done)
	tick := time.NewTicker(lockTTL / 3)
	defer tick.Stop()
	var warned int64 // the turn that was last found to take too long
	for {
		select {
		case <-hb.stop:
			return
		case <-hb.overdue:
		case <-tick.C:
		}
		if turn := hb.turn.Load(); turn != 0 && time.Since(time.Unix(0, turn)) >= c.cfg.Concurrency.MaxLockLifetime {
			if turn != warned {
				c.log.WarnContext(ctx, "chat: handler outlived MaxLockLifetime; its lock will lapse", "lock", lock.ID)
				warned = turn
			}
			continue // the next handler may still start in time
		}
		asked := time.Now() // the store may be slow to answer
		ok := false
		err := guard(context.WithoutCancel(ctx), func(ctx context.Context) (err error) {
			ok, err = c.state.ExtendLock(ctx, lock, lockTTL)
			return err
		})
		switch {
		case err == nil && ok:
			hb.until.Store(asked.Add(lockTTL).UnixNano())
		case err == nil:
			c.log.WarnContext(ctx, "chat: lost the lock while a handler was running", "lock", lock.ID)
			close(hb.lostFlag)
			return
		case hb.left() <= 0:
			c.log.WarnContext(ctx, "chat: lock lapsed while the state store was unreachable", "lock", lock.ID, "error", err)
			close(hb.lostFlag)
			return
		default:
			c.log.WarnContext(ctx, "chat: lock heartbeat failed", "lock", lock.ID, "error", err)
		}
	}
}

// slot limits the handlers that run at once in a thread.
type slot struct {
	running int
	waiting []chan struct{} // of those whose turn is yet to come, in order
}

// joinSlot asks for one of the limit places among the running handlers of key.
// ready is closed when it is free; those who ask first get theirs first. The
// caller calls release when it is done, or no longer wants the place.
func (c *Chat) joinSlot(key string, limit int) (ready <-chan struct{}, release func()) {
	c.turnsMu.Lock()
	defer c.turnsMu.Unlock()
	s := c.slots[key]
	if s == nil {
		s = &slot{}
		c.slots[key] = s
	}
	place := make(chan struct{})
	if s.running < limit {
		s.running++
		close(place)
	} else {
		s.waiting = append(s.waiting, place)
	}
	return place, func() {
		c.turnsMu.Lock()
		defer c.turnsMu.Unlock()
		if i := slices.Index(s.waiting, place); i >= 0 {
			s.waiting = slices.Delete(s.waiting, i, i+1)
			return
		}
		if len(s.waiting) > 0 {
			close(s.waiting[0]) // it takes over the place
			s.waiting = slices.Delete(s.waiting, 0, 1)
			return
		}
		if s.running--; s.running == 0 {
			delete(c.slots, key)
		}
	}
}

func (c *Chat) recordHistory(ctx context.Context, a Adapter, threadID string, m *Message) error {
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return err
	}
	if err := c.appendHistory(ctx, threadID, m); err != nil {
		return err
	}
	if channelID != threadID {
		return c.appendHistory(ctx, channelID, m)
	}
	return nil
}
