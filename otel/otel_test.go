package otel

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSpansAndMetrics(t *testing.T) {
	ctx := context.Background()
	spans := tracetest.NewSpanRecorder()
	reader := sdkmetric.NewManualReader()
	tel, err := New(Options{
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
		MeterProvider:  sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	})
	if err != nil {
		t.Fatal(err)
	}
	a := chattest.New("test")
	bot, err := chat.New(ctx, chat.Config{UserName: "bot", Adapters: []chat.Adapter{a}, State: memory.New(), Telemetry: tel, OnError: func(context.Context, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	bot.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		if m.Text == "@bot fail" {
			return errors.New("secret chat content")
		}
		_, err := th.Post(ctx, chat.Text("hi"))
		return err
	})
	m := a.Receive(ctx, "test:C1:T1", "@bot hello")
	a.Redeliver(ctx, m)
	a.Receive(ctx, "test:C1:T2", "@bot fail")
	bot.Webhook("test").ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
	if err := bot.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	var failedHandler, post sdktrace.ReadOnlySpan
	for _, s := range spans.Ended() {
		switch {
		case s.Name() == "chat.onNewMention" && s.Status().Code == codes.Error:
			failedHandler = s
		case s.Name() == "chat.thread.post":
			post = s
		}
	}
	if failedHandler == nil || failedHandler.Status().Description != "" || !hasAttr(failedHandler.Attributes(), attribute.String("chat.outcome", "error")) {
		t.Errorf("failed handler span %+v", failedHandler)
	}
	if post == nil || !post.Parent().IsValid() {
		t.Errorf("the post span has no parent: %+v", post)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	sums := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					sums[m.Name] += p.Value
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					sums[m.Name] += int64(p.Count)
				}
			}
		}
	}
	want := map[string]int64{
		"chat.webhook.count": 1, "chat.webhook.duration": 1, "chat.message.processed": 2, "chat.message.duplicate": 1,
		"chat.handler.duration": 2, "chat.handler.errors": 1, "chat.thread.post.duration": 1,
	}
	for name, n := range want {
		if sums[name] != n {
			t.Errorf("%s = %d, want %d (all: %v)", name, sums[name], n, sums)
		}
	}
}

func TestConvert(t *testing.T) {
	got := convert([]slog.Attr{slog.String("s", "x"), slog.Int("i", 3), slog.Bool("b", true), slog.Float64("f", 1.5)})
	want := []attribute.KeyValue{attribute.String("s", "x"), attribute.Int64("i", 3), attribute.Bool("b", true), attribute.Float64("f", 1.5)}
	if !slices.Equal(got, want) {
		t.Errorf("convert = %v", got)
	}
}

func hasAttr(attrs []attribute.KeyValue, want attribute.KeyValue) bool {
	return slices.Contains(attrs, want)
}
