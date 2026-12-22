package chat

import (
	"context"
	"strings"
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

// acceptInOrder is accept for an event other than a message. Its handlers run
// after those of the event before it with the same key; see inOrder.
func (c *Chat) acceptInOrder(ctx context.Context, span spanOf, a Adapter, kind, deliveryID, key string, handle func(ctx context.Context) error) error {
	return c.accept(ctx, span,
		func(ctx context.Context) (bool, error) {
			isNew, err := c.isNewEvent(ctx, a, kind, deliveryID)
			if isNew && err == nil {
				handle = c.inOrder(key, handle)
			}
			return isNew, err
		},
		func(ctx context.Context) error { return handle(ctx) },
	)
}

// inOrder gives an event its place among those with the same key, such as the
// edits of one message, and returns a handle that waits until the one before
// has been handled. It waits no longer than eventTimeout, so that a handler
// that takes long does not hold the next event up.
func (c *Chat) inOrder(key string, handle func(ctx context.Context) error) func(ctx context.Context) error {
	place := c.arrivals.join(key)
	return func(ctx context.Context) error {
		defer place.settle()
		place.wait(ctx, eventTimeout)
		return handle(ctx)
	}
}

// startInOrder is inOrder for events that have no key of their own: each
// waits only until the handlers of the one before have started.
func (c *Chat) startInOrder(key string, handle func(ctx context.Context) error) func(ctx context.Context) error {
	place := c.arrivals.join(key)
	return func(ctx context.Context) error {
		place.wait(ctx, eventTimeout)
		place.settle()
		return handle(ctx)
	}
}

// eventKey is the key of inOrder for the events of one kind about a message.
func eventKey(kind string, a Adapter, threadID, messageID, userID string) string {
	where := threadID
	if a != nil {
		// Two events may name the message's thread differently.
		if channelID, err := a.ChannelID(threadID); err == nil {
			where = channelID
		}
	}
	return strings.Join([]string{kind, adapterName(a), where, messageID, userID}, "\x00")
}

// arrivals keeps the messages of a channel in the order they came in until
// each has the lock or its place in the queue, and other events until they
// have been handled. Everything is handled in a goroutine of its own, and
// goroutines start in any order.
type arrivals struct {
	mu   sync.Mutex
	last map[string]*arrival // the newest of each channel or event key
}

// arrival is the place of one message or event among those with its key.
type arrival struct {
	before  *arrival      // or nil when there is none to wait for
	started chan struct{} // closed when its wait is over
	settled chan struct{}
	settle  func() // lets the next one go on; only the first call counts
}

// join returns the place behind those that came in before with the same key.
func (as *arrivals) join(key string) *arrival {
	as.mu.Lock()
	defer as.mu.Unlock()
	a := &arrival{before: as.last[key], started: make(chan struct{}), settled: make(chan struct{})}
	a.settle = sync.OnceFunc(func() {
		as.mu.Lock()
		defer as.mu.Unlock()
		close(a.settled)
		if as.last[key] == a {
			delete(as.last, key)
		}
	})
	if as.last == nil {
		as.last = make(map[string]*arrival)
	}
	as.last[key] = a
	return a
}

// wait returns when the one before has settled. It is called once. It gives up
// when that takes longer than limit from when the one before could go on: late
// is better than never. Counting from there keeps the order of those behind.
func (a *arrival) wait(ctx context.Context, limit time.Duration) {
	defer close(a.started)
	before := a.before
	if before == nil {
		return
	}
	a.before = nil // or each would keep all before it in memory
	if waitFor(ctx, before.settled, before.started, startTimeout) {
		waitFor(ctx, before.settled, nil, limit)
	}
}

// waitFor returns when done or either is closed, ctx ends or limit has passed.
// It reports whether that was either.
func waitFor(ctx context.Context, done, either <-chan struct{}, limit time.Duration) bool {
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	select {
	case <-done:
	case <-either:
		return true
	case <-timeout.C:
	case <-ctx.Done():
	}
	return false
}

const (
	// arrivalTimeout is how long a message waits for the one before it, which
	// may be stuck in the state store.
	arrivalTimeout = 10 * time.Second
	// eventTimeout is how long an event waits for the handlers of the one
	// before it. A press that opens a modal must do so within three seconds.
	eventTimeout = time.Second
	// startTimeout is for when the one before does not even start, because
	// Config.Go did not run it.
	startTimeout = 30 * time.Second
)
