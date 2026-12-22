package chat

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
)

// Telemetry observes what a Chat does, for traces and metrics. Set it in
// Config.Telemetry; package otel implements it with OpenTelemetry.
//
// The Chat starts a span for each webhook call ("chat.webhook"), each
// incoming message ("chat.processMessage") and other event
// ("chat.processReaction", ...), the deduplication and lock steps
// ("chat.deduplicate", "chat.acquireLock"), each handler run
// ("chat.onNewMention", "chat.onSubscribedMessage", "chat.onDirectMessage",
// "chat.onNewMessage") and each post ("chat.thread.post",
// "chat.channel.post"). Attributes are low-cardinality: the platform, the
// concurrency strategy, outcomes and status codes, never message content,
// IDs or error text. The names and attributes are the TypeScript SDK's.
type Telemetry interface {
	// StartSpan starts an operation and returns the context to run it in.
	StartSpan(ctx context.Context, name string, attrs ...slog.Attr) (context.Context, Span)
	// Record observes a decision about a message.
	Record(ctx context.Context, e TelemetryEvent)
}

// Span is an operation started by Telemetry.StartSpan.
type Span interface {
	// End ends the operation. failed reports that it returned an error;
	// attrs describe its result, such as "chat.outcome" "dropped" for a
	// message the concurrency strategy turned away.
	End(failed bool, attrs ...slog.Attr)
}

// TelemetryEvent is a decision the Chat made about a message.
type TelemetryEvent struct {
	Type     TelemetryEventType
	Platform string
	Strategy Strategy
	// Outcome is "success" or "error", for EventMessageProcessed.
	Outcome string
	// Reason is "lock_conflict" or "queue_full", for EventMessageDropped.
	Reason string
	// Depth is the queue's length after the message joined it, for
	// EventMessageEnqueued.
	Depth int
}

// TelemetryEventType says what a TelemetryEvent records.
type TelemetryEventType string

// Telemetry event types.
const (
	// EventMessageProcessed records a message that ran a handler, or failed.
	EventMessageProcessed TelemetryEventType = "message.processed"
	// EventMessageDropped records a message turned away because its thread
	// was busy or its queue full.
	EventMessageDropped TelemetryEventType = "message.dropped"
	// EventMessageEnqueued records a message queued behind a running
	// handler.
	EventMessageEnqueued TelemetryEventType = "message.enqueued"
)

// Attribute keys the Chat sets on spans.
const (
	AttrPlatform    = "chat.platform"
	AttrEvent       = "chat.event"
	AttrConcurrency = "chat.concurrency"
	AttrOutcome     = "chat.outcome"
	AttrDuplicate   = "chat.duplicate"
	AttrLockAcquire = "chat.lock.acquired"
	AttrStatusCode  = "http.response.status_code"
)

// trace runs op in a span named name. describe, when not nil, returns
// attributes for the result; an outcome among them decides whether the
// span failed, so an expected error such as a dropped message is not one.
func (c *Chat) trace(ctx context.Context, name string, attrs []slog.Attr, op func(ctx context.Context) error, describe func(err error) []slog.Attr) error {
	ctx, end := c.startSpan(ctx, spanOf{name, attrs, describe})
	err := errPanicked // unless op returns
	defer func() { end(err) }()
	err = op(ctx)
	return err
}

// errPanicked ends the span of a function that panicked.
var errPanicked = errors.New("chat: panicked")

// spanOf describes a span: its name and attributes, and as trace has it,
// how its result is described.
type spanOf struct {
	name     string
	attrs    []slog.Attr
	describe func(err error) []slog.Attr
}

// eventSpan is the span of a Process method's event.
func eventSpan(name, event string, a Adapter) spanOf {
	return spanOf{name: name, attrs: append(platformAttrs(a), slog.String(AttrEvent, event))}
}

// startSpan starts the span s, which the caller ends with its result.
func (c *Chat) startSpan(ctx context.Context, s spanOf) (context.Context, func(err error)) {
	if c.cfg.Telemetry == nil {
		return ctx, func(error) {}
	}
	ctx, span := c.cfg.Telemetry.StartSpan(ctx, s.name, s.attrs...)
	return ctx, func(err error) {
		var result []slog.Attr
		if s.describe != nil {
			result = s.describe(err)
		}
		failed := err != nil
		for _, a := range result {
			if a.Key == AttrOutcome {
				failed = a.Value.String() == "error"
			}
		}
		span.End(failed, result...)
	}
}

// traced runs op in a span named name on a's platform and returns its
// result.
func traced[T any](ctx context.Context, c *Chat, name string, a Adapter, op func(ctx context.Context) (T, error)) (T, error) {
	var v T
	err := c.trace(ctx, name, platformAttrs(a), func(ctx context.Context) error {
		var err error
		v, err = op(ctx)
		return err
	}, nil)
	return v, err
}

// record passes e to the Telemetry, if any.
func (c *Chat) record(ctx context.Context, e TelemetryEvent) {
	if c.cfg.Telemetry != nil {
		c.cfg.Telemetry.Record(ctx, e)
	}
}

// traceEvent wraps a Process method's task in a span for event.
func (c *Chat) traceEvent(name, event string, a Adapter, task func(ctx context.Context) error) func(ctx context.Context) error {
	if c.cfg.Telemetry == nil {
		return task
	}
	return func(ctx context.Context) error {
		return c.trace(ctx, name, eventSpan(name, event, a).attrs, task, nil)
	}
}

// tracedWebhook wraps an adapter's webhook handler in a "chat.webhook"
// span with the response's status code.
func (c *Chat) tracedWebhook(a Adapter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		_ = c.trace(r.Context(), "chat.webhook", []slog.Attr{slog.String(AttrPlatform, a.Name())},
			func(ctx context.Context) error {
				a.ServeHTTP(rec, r.WithContext(ctx))
				return nil
			},
			func(error) []slog.Attr {
				attrs := []slog.Attr{slog.Int(AttrStatusCode, rec.status)}
				switch {
				case rec.status >= 500:
					attrs = append(attrs, slog.String(AttrOutcome, "error"))
				case rec.status >= 400:
					attrs = append(attrs, slog.String(AttrOutcome, "rejected"))
				}
				return attrs
			})
	})
}

// statusRecorder remembers the status code a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// platformAttrs returns the platform attribute of a.
func platformAttrs(a Adapter) []slog.Attr {
	return []slog.Attr{slog.String(AttrPlatform, adapterName(a))}
}
