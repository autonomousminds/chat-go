package chat

import (
	"context"
	"sync"
	"time"
)

// arrive gives a message in a thread its place among those of the thread's
// channel. The caller passes it on to route.
func (c *Chat) arrive(a Adapter, threadID string) (*arrival, error) {
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return nil, err
	}
	return c.arrivals.join(channelID), nil
}

// arrivals keeps the messages of a channel in the order they came in until
// each has the lock or its place in the queue. Every message is handled in a
// goroutine of its own, and goroutines start in any order.
type arrivals struct {
	mu   sync.Mutex
	last map[string]*arrival // the newest of each channel, by channel ID
}

// arrival is the place of one message among those of its channel.
type arrival struct {
	before  <-chan struct{} // closed when the message before it has settled, or nil
	settled chan struct{}
	settle  func() // lets the next message go on; only the first call counts
}

// join gives a message the place behind those that came in before it.
func (as *arrivals) join(channelID string) *arrival {
	as.mu.Lock()
	defer as.mu.Unlock()
	a := &arrival{settled: make(chan struct{})}
	if before := as.last[channelID]; before != nil {
		a.before = before.settled
	}
	a.settle = sync.OnceFunc(func() {
		as.mu.Lock()
		defer as.mu.Unlock()
		close(a.settled)
		if as.last[channelID] == a {
			delete(as.last, channelID)
		}
	})
	if as.last == nil {
		as.last = make(map[string]*arrival)
	}
	as.last[channelID] = a
	return a
}

// wait returns when it is the message's turn to take the lock. It gives up
// after arrivalTimeout: a late message is better than none.
func (a *arrival) wait(ctx context.Context) {
	if a.before == nil {
		return
	}
	timeout := time.NewTimer(arrivalTimeout)
	defer timeout.Stop()
	select {
	case <-a.before:
	case <-timeout.C:
	case <-ctx.Done():
	}
}

// arrivalTimeout is how long a message waits for the one before it, which may
// be stuck in the state store.
const arrivalTimeout = 10 * time.Second
