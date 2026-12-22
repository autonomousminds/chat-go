package chat

import (
	"context"
	"sync"
	"time"
)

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
	h := &holder{threadQueue: q}
	return h.hold(ctx, lock, h.recover)
}

// watchPeriod is how often a queue is looked at while messages wait in it for
// another holder of the lock.
const watchPeriod = 5 * time.Second

// watches are the queues that threadQueue.watch looks after, by key.
type watches struct {
	mu      sync.Mutex
	ends    map[string]time.Time // when each watch ends
	holders map[string]int       // the calls of holder.hold that are running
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
