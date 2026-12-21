// Package otel records a Chat's operations with OpenTelemetry: a span for
// each webhook call, message, handler and post, and metrics for webhooks,
// messages, handlers, posts, deduplication, lock contention and queues.
//
//	tel, err := otel.New(otel.Options{})
//	if err != nil { ... }
//	bot, err := chat.New(ctx, chat.Config{Telemetry: tel, ...})
//
// The span names, metric names and attributes are the TypeScript SDK's, so
// dashboards work for both.
package otel

import (
	"context"
	"log/slog"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Scope is the instrumentation scope name of the tracer and meter.
const Scope = "chat"

// Options chooses the providers. Nil providers are the global ones, which
// follow a provider the application installs later.
type Options struct {
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

// Telemetry implements chat.Telemetry with OpenTelemetry. It is safe for
// concurrent use.
type Telemetry struct {
	tracer trace.Tracer
	m      instruments
}

var _ chat.Telemetry = (*Telemetry)(nil)

// New returns a Telemetry that records with the providers of opts.
func New(opts Options) (*Telemetry, error) {
	tp, mp := opts.TracerProvider, opts.MeterProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	m, err := newInstruments(mp.Meter(Scope))
	if err != nil {
		return nil, err
	}
	return &Telemetry{tracer: tp.Tracer(Scope), m: m}, nil
}

// StartSpan implements chat.Telemetry.
func (t *Telemetry) StartSpan(ctx context.Context, name string, attrs ...slog.Attr) (context.Context, chat.Span) {
	ctx, span := t.tracer.Start(ctx, name, trace.WithAttributes(convert(attrs)...))
	platform := ""
	for _, a := range attrs {
		if a.Key == chat.AttrPlatform {
			platform = a.Value.String()
		}
	}
	return ctx, &operation{t: t, ctx: ctx, span: span, name: name, platform: platform, start: time.Now()}
}

// Record implements chat.Telemetry.
func (t *Telemetry) Record(ctx context.Context, e chat.TelemetryEvent) {
	labels := []attribute.KeyValue{
		attribute.String(chat.AttrPlatform, e.Platform),
		attribute.String(chat.AttrConcurrency, string(e.Strategy)),
	}
	switch e.Type {
	case chat.EventMessageProcessed:
		t.m.messages.Add(ctx, 1, metric.WithAttributes(append(labels, attribute.String(chat.AttrOutcome, e.Outcome))...))
	case chat.EventMessageDropped:
		t.m.dropped.Add(ctx, 1, metric.WithAttributes(append(labels, attribute.String("chat.reason", e.Reason))...))
	case chat.EventMessageEnqueued:
		t.m.queueDepth.Record(ctx, int64(e.Depth), metric.WithAttributes(labels...))
	}
}

// operation is a span started by StartSpan.
type operation struct {
	t        *Telemetry
	ctx      context.Context
	span     trace.Span
	name     string
	platform string
	start    time.Time
}

// End implements chat.Span. The outcome is the one the Chat described, or
// "error" for a failure or a 5xx response, "rejected" for a 4xx response,
// and "success" otherwise. Failed spans get an error status with no
// description, since error text can hold private chat content.
func (o *operation) End(failed bool, attrs ...slog.Attr) {
	duration := time.Since(o.start).Seconds()
	outcome, status := "success", 0
	for _, a := range attrs {
		switch a.Key {
		case chat.AttrOutcome:
			outcome = a.Value.String()
		case chat.AttrStatusCode:
			status = int(a.Value.Int64())
		}
	}
	switch {
	case failed || status >= 500:
		outcome = "error"
	case status >= 400:
		outcome = "rejected"
	}
	o.t.m.finished(o.ctx, o.name, o.platform, attrs, outcome, status, duration)
	o.span.SetAttributes(convert(attrs)...)
	o.span.SetAttributes(attribute.String(chat.AttrOutcome, outcome))
	if outcome == "error" {
		o.span.SetStatus(codes.Error, "")
	}
	o.span.End()
}

// instruments are the Chat's metrics.
type instruments struct {
	webhooks        metric.Int64Counter
	webhookDuration metric.Float64Histogram
	messages        metric.Int64Counter
	duplicates      metric.Int64Counter
	dropped         metric.Int64Counter
	handlerDuration metric.Float64Histogram
	handlerErrors   metric.Int64Counter
	threadPost      metric.Float64Histogram
	channelPost     metric.Float64Histogram
	contention      metric.Int64Counter
	queueDepth      metric.Int64Histogram
}

var durationBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

func newInstruments(m metric.Meter) (instruments, error) {
	var in instruments
	var errs []error
	counter := func(name, unit, description string) metric.Int64Counter {
		c, err := m.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(description))
		errs = append(errs, err)
		return c
	}
	duration := func(name, description string) metric.Float64Histogram {
		h, err := m.Float64Histogram(name, metric.WithUnit("s"), metric.WithDescription(description),
			metric.WithExplicitBucketBoundaries(durationBuckets...))
		errs = append(errs, err)
		return h
	}
	in.webhooks = counter("chat.webhook.count", "{request}", "Completed webhook calls, including failures.")
	in.webhookDuration = duration("chat.webhook.duration", "Time until the adapter returns a response or throws.")
	in.messages = counter("chat.message.processed", "{message}", "Message dispatches, including failed dispatches.")
	in.duplicates = counter("chat.message.duplicate", "{message}", "Deliveries skipped by deduplication.")
	in.dropped = counter("chat.message.dropped", "{message}", "Messages rejected on lock conflict or by the drop-newest policy.")
	in.handlerDuration = duration("chat.handler.duration", "Time spent executing a single registered handler.")
	in.handlerErrors = counter("chat.handler.errors", "{error}", "Handler invocations that threw or rejected.")
	in.threadPost = duration("chat.thread.post.duration", "Time to complete a thread post, including streaming.")
	in.channelPost = duration("chat.channel.post.duration", "Time to complete a channel post, including streaming.")
	in.contention = counter("chat.lock.contention", "{attempt}", "Lock attempts that found the lock busy.")
	var err error
	in.queueDepth, err = m.Int64Histogram("chat.queue.depth", metric.WithUnit("{message}"),
		metric.WithDescription("Depth of the queue a message joined, right after each enqueue."),
		metric.WithExplicitBucketBoundaries(1, 2, 3, 5, 10, 25, 50, 100))
	errs = append(errs, err)
	for _, err := range errs {
		if err != nil {
			return instruments{}, err
		}
	}
	return in, nil
}

// finished records the metrics of a finished span.
func (in instruments) finished(ctx context.Context, name, platform string, attrs []slog.Attr, outcome string, status int, seconds float64) {
	labels := []attribute.KeyValue{attribute.String(chat.AttrPlatform, platform), attribute.String(chat.AttrOutcome, outcome)}
	switch {
	case name == "chat.webhook":
		if status != 0 {
			labels = append(labels, attribute.Int(chat.AttrStatusCode, status))
		}
		in.webhooks.Add(ctx, 1, metric.WithAttributes(labels...))
		in.webhookDuration.Record(ctx, seconds, metric.WithAttributes(labels...))
	case strings.HasPrefix(name, "chat.on"):
		handler := strings.TrimPrefix(name, "chat.")
		in.handlerDuration.Record(ctx, seconds, metric.WithAttributes(append(labels, attribute.String("chat.handler", handler))...))
		if outcome == "error" {
			in.handlerErrors.Add(ctx, 1, metric.WithAttributes(attribute.String(chat.AttrPlatform, platform), attribute.String("chat.handler", handler)))
		}
	case name == "chat.thread.post":
		in.threadPost.Record(ctx, seconds, metric.WithAttributes(labels...))
	case name == "chat.channel.post":
		in.channelPost.Record(ctx, seconds, metric.WithAttributes(labels...))
	case name == "chat.deduplicate" && boolAttr(attrs, chat.AttrDuplicate, false):
		in.duplicates.Add(ctx, 1, metric.WithAttributes(attribute.String(chat.AttrPlatform, platform)))
	case name == "chat.acquireLock" && !boolAttr(attrs, chat.AttrLockAcquire, true):
		in.contention.Add(ctx, 1, metric.WithAttributes(attribute.String(chat.AttrPlatform, platform)))
	}
}

// boolAttr returns the boolean attribute key, or def when it is missing.
func boolAttr(attrs []slog.Attr, key string, def bool) bool {
	for _, a := range attrs {
		if a.Key == key && a.Value.Kind() == slog.KindBool {
			return a.Value.Bool()
		}
	}
	return def
}

// convert turns slog attributes into OpenTelemetry attributes.
func convert(attrs []slog.Attr) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		v := a.Value.Resolve()
		switch v.Kind() {
		case slog.KindBool:
			out = append(out, attribute.Bool(a.Key, v.Bool()))
		case slog.KindInt64:
			out = append(out, attribute.Int64(a.Key, v.Int64()))
		case slog.KindUint64:
			out = append(out, attribute.Int64(a.Key, int64(v.Uint64())))
		case slog.KindFloat64:
			out = append(out, attribute.Float64(a.Key, v.Float64()))
		default:
			out = append(out, attribute.String(a.Key, v.String()))
		}
	}
	return out
}
