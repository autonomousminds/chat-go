package chat

import (
	"time"

	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
)

// Shutdown stops the Chat. From the moment it is called, webhooks mounted
// with Webhook answer 503 Service Unavailable, so the platform delivers the
// event again later, and events from adapters that hold a connection are
// refused with ErrShutdown. It then waits for the work already accepted,
// including what running handlers start with Host.Go, and closes the
// adapters.
//
// When ctx ends first, Shutdown cancels the running handlers' contexts, with
// ErrShutdown as the cause, and returns ctx's error. Before that it waits up
// to two seconds longer for what the cancelled work leaves behind: a reply
// that was being streamed gets the text that arrived, and messages that had no
// turn go back to the queue. Calling Shutdown again waits again; adapters are
// closed once.
func (c *Chat) Shutdown(ctx context.Context) error {
	var err error
	idle := c.work.close()
	select {
	case <-idle:
	case <-ctx.Done():
		select {
		case <-idle: // there was nothing to give up on
		default:
			err = context.Cause(ctx)
			c.cancel()
			select {
			case <-idle:
			case <-time.After(shutdownGrace):
			}
		}
	}
	c.cancel()
	c.closeOnce.Do(func() { err = errors.Join(err, closeAll(ctx, c.order)) })
	return err
}

// shutdownGrace is how long Shutdown waits for work that it has cancelled. The
// process may exit as soon as Shutdown returns.
const shutdownGrace = 2 * time.Second

// closeAll closes the adapters that hold connections.
func closeAll(ctx context.Context, adapters []Adapter) error {
	var errs []error
	for _, a := range adapters {
		if closer, ok := a.(Closer); ok {
			errs = append(errs, closer.Close(ctx))
		}
	}
	return errors.Join(errs...)
}

// background runs task outside the caller's request, with a context that
// keeps the request's values and ends when the Chat shuts down. A task that
// panics fails with a *PanicError.
func (c *Chat) background(ctx context.Context, task func(ctx context.Context) error) {
	if err := c.start(ctx, task); err != nil {
		c.reportError(ctx, err)
	}
}

// start is background for a caller that deals with ErrShutdown itself.
func (c *Chat) start(ctx context.Context, task func(ctx context.Context) error) error {
	ctx, done, err := c.work.begin(context.WithoutCancel(ctx))
	if err != nil {
		return err
	}
	run := func() {
		defer done()
		ctx, cancel := c.untilShutdown(ctx)
		defer cancel()
		if err := guard(ctx, task); err != nil {
			c.reportError(ctx, err)
		}
	}
	if c.cfg.Go != nil {
		c.cfg.Go(run)
		return nil
	}
	go run()
	return nil
}

// recordTimeout is how long an event waits for the state store. Platforms wait
// for their answer no longer than that.
const recordTimeout = 10 * time.Second

// accept takes an event in one span and two steps. First, before the adapter
// answers the platform, record notes the event in the state store and reports
// whether it is new. Then handle runs in the background, if it is.
//
// An error means that the Chat has not taken the event. It goes to
// Config.OnError too: the application should know that its state store is
// down, whatever the adapter does with the error.
func (c *Chat) accept(ctx context.Context, span spanOf, record func(ctx context.Context) (bool, error), handle func(ctx context.Context) error) error {
	// Not cancelled with the request: the platform could hang up when the
	// event was just recorded, and its redelivery would be a duplicate.
	ctx = context.WithoutCancel(ctx)
	err := c.foreground(ctx, func(ctx context.Context) error {
		ctx, end := c.startSpan(ctx, span)
		var isNew bool
		err := guard(ctx, func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, recordTimeout)
			defer cancel()
			var err error
			isNew, err = record(ctx)
			return err
		})
		if err != nil || !isNew {
			end(err)
			return err
		}
		c.background(ctx, func(ctx context.Context) error {
			err := guard(ctx, handle)
			end(err)
			return err
		})
		return nil
	})
	if err != nil {
		c.reportError(ctx, err)
	}
	return err
}

// foreground runs task in the caller's goroutine, under ctx, as work that
// Shutdown waits for.
func (c *Chat) foreground(ctx context.Context, task func(ctx context.Context) error) error {
	ctx, done, err := c.work.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := c.untilShutdown(ctx)
	defer cancel()
	return guard(ctx, task)
}

// accepting wraps a webhook so that Shutdown waits for the requests being
// served and turns new ones away.
func (c *Chat) accepting(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, done, err := c.work.begin(r.Context())
		if err != nil {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		defer done()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

// untilShutdown returns a copy of ctx that is also cancelled, with cause
// ErrShutdown, when Shutdown gives up waiting or finishes.
func (c *Chat) untilShutdown(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(c.ctx, func() { cancel(ErrShutdown) })
	return ctx, func() {
		stop()
		cancel(context.Canceled)
	}
}

// reportError hands an error that has no caller to return to to the
// application.
func (c *Chat) reportError(ctx context.Context, err error) {
	if c.cfg.OnError != nil {
		failure := guard(ctx, func(ctx context.Context) error {
			c.cfg.OnError(ctx, err)
			return nil
		})
		if failure == nil {
			return
		}
		c.log.ErrorContext(ctx, "chat: Config.OnError panicked", "error", failure)
	}
	if errors.Is(err, ErrLocked) {
		// Dropping messages is what the Drop strategy is for.
		c.log.InfoContext(ctx, "chat: message dropped, its thread is busy", "error", err)
		return
	}
	if errors.Is(err, ErrTurnAborted) {
		c.log.InfoContext(ctx, "chat: turn stopped", "error", err)
		return
	}
	if p, ok := errors.AsType[*PanicError](err); ok {
		c.log.ErrorContext(ctx, "chat: handler panicked", "error", err, "stack", string(p.Stack))
		return
	}
	c.log.ErrorContext(ctx, "chat: handler failed", "error", err)
}

// guard runs task and turns a panic in it into a *PanicError, so that one
// bad message cannot take the whole process down.
func guard(ctx context.Context, task func(ctx context.Context) error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = &PanicError{Value: v, Stack: debug.Stack()}
		}
	}()
	return task(ctx)
}

// A PanicError is a panic in a handler or background task. The Chat
// recovers it and treats it like an error the handler returned.
type PanicError struct {
	// Value is the value passed to panic.
	Value any
	// Stack is the stack trace of the goroutine that panicked.
	Stack []byte
}

func (e *PanicError) Error() string { return fmt.Sprintf("chat: handler panicked: %v", e.Value) }

// Unwrap returns the panic's value if it is an error.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// workload counts the work a Chat has accepted and not finished. Once
// closed it accepts only work started by work that is still running.
//
// It is not a sync.WaitGroup because work may start while Shutdown waits.
type workload struct {
	mu      sync.Mutex
	running int
	closed  bool
	idle    chan struct{} // closed when closed and nothing is running
}

func newWorkload() *workload { return &workload{idle: make(chan struct{})} }

// begin accepts a piece of work, or returns ErrShutdown. The caller calls
// done when the work ends, and runs it under the returned context, which
// marks what it starts as part of it.
func (w *workload) begin(ctx context.Context) (_ context.Context, done func(), err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	nested := ctx.Value(workloadKey{}) == w && w.running > 0
	if w.closed && !nested {
		return ctx, nil, ErrShutdown
	}
	w.running++
	return context.WithValue(ctx, workloadKey{}, w), sync.OnceFunc(w.end), nil
}

func (w *workload) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running--
	w.settle()
}

// close refuses new work and returns a channel that is closed once the
// accepted work has ended.
func (w *workload) close() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.settle()
	return w.idle
}

// isClosed reports whether close was called.
func (w *workload) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// settle closes idle when there is nothing left to wait for. Nothing can
// start after that, so it stays closed.
func (w *workload) settle() {
	if !w.closed || w.running > 0 {
		return
	}
	select {
	case <-w.idle:
	default:
		close(w.idle)
	}
}

type workloadKey struct{}
