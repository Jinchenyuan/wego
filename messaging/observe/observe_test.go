package observe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func scrape(r *Registry) string {
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

func TestTracingRetry(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	provider := sdk.NewTracerProvider(sdk.WithSpanProcessor(rec))
	defer provider.Shutdown(t.Context())
	tracing := Tracing(provider)
	var logs bytes.Buffer
	logging := Logging(slog.New(slog.NewJSONHandler(&logs, nil)), 0)
	registry := NewRegistry()
	stream, err := memory.New()
	check(t, err)
	defer stream.Close(t.Context())
	svc, err := messaging.New(messaging.WithStream(stream), messaging.WithObserver(registry), messaging.WithGroupStats(0),
		messaging.WithPublishMiddleware(tracing, logging), messaging.WithConsumeMiddleware(tracing, logging), messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
	check(t, err)
	done := make(chan struct{})
	payload := []byte{255, 0, 128}
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Retry: messaging.RetryPolicy{MaxDeliver: 2}, Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
		if !bytes.Equal(payload, d.Data) || d.Headers["traceparent"] == "" || baggage.FromContext(ctx).Member("tenant").Value() != "secret" || !trace.SpanContextFromContext(ctx).IsValid() {
			t.Error("lost payload, span or baggage")
		}
		if d.Attempt == 1 {
			d.Headers["traceparent"] = "corrupt"
			d.Data[0] = 0
			return errors.New("secret")
		}
		close(done)
		return nil
	})})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check(t, svc.Start(ctx))
	bag, err := baggage.Parse("tenant=secret")
	check(t, err)
	headers := map[string]string{"private": "secret", "traceparent": "stale"}
	_, err = svc.Publish(baggage.ContextWithBaggage(ctx, bag), "orders", messaging.Message{MessageID: "event-42", Data: payload, Headers: headers})
	check(t, err)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	check(t, svc.Stop(ctx))
	if len(headers) != 2 || headers["traceparent"] != "stale" || payload[0] != 255 {
		t.Fatal("caller data changed")
	}
	var producer sdk.ReadOnlySpan
	var attempts []sdk.ReadOnlySpan
	for _, span := range rec.Ended() {
		if got := span.InstrumentationScope().Name; got != "github.com/Jinchenyuan/wego/messaging" {
			t.Errorf("unexpected instrumentation scope %q", got)
		}
		if strings.Contains(fmt.Sprint(span.Attributes(), span.Events(), span.Status()), "secret") {
			t.Error("leaked private data")
		}
		switch span.SpanKind() {
		case trace.SpanKindProducer:
			producer = span
		case trace.SpanKindConsumer:
			attempts = append(attempts, span)
		}
	}
	if producer == nil || len(attempts) != 2 {
		t.Fatal(rec.Ended())
	}
	for i, span := range attempts {
		if !span.Parent().IsRemote() || span.Parent().SpanID() != producer.SpanContext().SpanID() || span.SpanContext().TraceID() != producer.SpanContext().TraceID() ||
			(span.Status().Code == codes.Error) != (i == 0) {
			t.Fatal(span)
		}
		attrs := map[string]string{}
		for _, a := range span.Attributes() {
			attrs[string(a.Key)] = a.Value.Emit()
		}
		if attrs["wego.settlement"] != []string{"retry", "ack"}[i] || attrs["wego.attempt"] != strconv.Itoa(i+1) {
			t.Fatal(attrs)
		}
	}
	if strings.Contains(logs.String(), "secret") || !strings.Contains(logs.String(), attempts[0].SpanContext().SpanID().String()) ||
		!strings.Contains(logs.String(), "event-42") || strings.Count(logs.String(), "Messaging completed") != 1 {
		t.Fatal(logs.String())
	}
	body := scrape(registry)
	for _, want := range []string{
		`published_total{service="messaging",topic="orders",group="",result="ok"} 1`,
		`in_flight{service="messaging",topic="orders",group="g"} 0`,
		`delivery_delay_seconds_count{service="messaging",topic="orders",group="g"} 2`,
		`deliveries_total{service="messaging",topic="orders",group="g",result="error"} 1`,
		`handler_duration_seconds_count{service="messaging",topic="orders",group="g",result="ok"} 1`,
		`retries_total{service="messaging",topic="orders",group="g"} 1`,
		`settlements_total{service="messaging",topic="orders",group="g",operation="ack",result="ok"} 1`,
		`runtime_errors_total{service="messaging",topic="orders",group="g",operation="handle",result="error"} 1`,
	} {
		if !strings.Contains(body, "wego_messaging_"+want+"\n") {
			t.Errorf("missing %s in %s", want, body)
		}
	}
	if strings.Contains(body, "secret") || strings.Contains(body, "event-42") {
		t.Fatal(body)
	}
}

func TestLogging(t *testing.T) {
	var logs bytes.Buffer
	_, finish, err := Logging(slog.New(slog.NewTextHandler(&logs, nil)), time.Second)(t.Context(), messaging.OperationInfo{Operation: "publish"})
	check(t, err)
	finish(messaging.Result{Duration: time.Millisecond})
	finish(messaging.Result{Duration: time.Second})
	finish(messaging.Result{Err: context.DeadlineExceeded})
	if strings.Count(logs.String(), "Messaging completed") != 2 || !strings.Contains(logs.String(), "result=timeout") {
		t.Fatal(logs.String())
	}
}

func TestRegistrySnapshots(t *testing.T) {
	r := NewRegistry()
	r.Observe(messaging.Event{Kind: messaging.EventGroupStats, Stats: messaging.GroupStats{Lag: 3, Pending: 2, Delayed: 1, DeadLetters: 4}})
	good := scrape(r)
	r.Observe(messaging.Event{Kind: messaging.EventGroupStats, Err: context.DeadlineExceeded})
	got := scrape(r)
	for _, line := range strings.Split(good, "\n") {
		if !strings.Contains(got, line) {
			t.Fatal(got)
		}
	}
	if !strings.Contains(got, "stats_collection_errors_total") || !strings.Contains(got, "stats_last_success_timestamp_seconds") || !strings.Contains(got, "group_lag") {
		t.Fatal(got)
	}
	r.Observe(messaging.Event{Kind: messaging.EventGroupStats, Stats: messaging.GroupStats{Lag: -1}})
	if strings.Contains(scrape(r), "group_lag") {
		t.Fatal("unknown lag exposed")
	}
	for _, err := range []error{nil, context.Canceled} {
		r.Observe(messaging.Event{Kind: messaging.EventSettlement, Operation: "dead_letter", Err: err})
		r.Observe(messaging.Event{Kind: messaging.EventLeaseExtension, Err: err})
	}
	r.Observe(messaging.Event{Kind: messaging.EventPublish, Topic: "a\n\"\\", Duration: 1500 * time.Millisecond, Err: context.DeadlineExceeded})
	body := scrape(r)
	for _, line := range []string{
		`dead_letters_total{service="",topic="",group=""} 1`,
		`settlements_total{service="",topic="",group="",operation="dead_letter",result="canceled"} 1`,
		`lease_extensions_total{service="",topic="",group="",result="ok"} 1`,
		`publish_duration_seconds_sum{service="",topic="a\n\"\\",group="",result="timeout"} 1.5`,
	} {
		if !strings.Contains(body, "wego_messaging_"+line+"\n") {
			t.Errorf("missing %q in %s", line, body)
		}
	}
	if !slices.IsSorted(strings.Split(strings.TrimSpace(body), "\n")) || body != scrape(r) {
		t.Fatal("unstable exposition")
	}
}

func TestConcurrentBoundedRegistry(t *testing.T) {
	r := NewRegistry()
	r.Observe(messaging.Event{Kind: messaging.EventPublish, Service: strings.Repeat("x", 129)})
	var wg sync.WaitGroup
	for n := range 4 {
		wg.Go(func() {
			for i := range maxRoutes {
				s := strconv.Itoa(i + n*maxRoutes)
				r.Observe(messaging.Event{Kind: messaging.EventRuntimeError, Topic: s, Operation: "dynamic-" + s, Err: errors.New("private")})
			}
		})
	}
	wg.Go(func() {
		for range 3 {
			scrape(r)
		}
	})
	wg.Wait()
	got := scrape(r)
	if len(r.routes) != maxRoutes || len(r.values) != maxRoutes+4 || !strings.Contains(got, "_other") || strings.Contains(got, "dynamic-") || strings.Contains(got, "private") {
		t.Fatal(len(r.routes), len(r.values))
	}
}

func TestBoundedSpanCache(t *testing.T) {
	cache := spanCache{routes: make(map[spanRoute]spanSpec)}
	long := strings.Repeat("x", 129)
	if got := cache.spec(spanRoute{"s", long, trace.SpanKindProducer}); got.name != "publish "+long || len(cache.routes) != 0 {
		t.Fatal(got.name)
	}
	var wg sync.WaitGroup
	for n := range 4 {
		wg.Go(func() {
			kind, prefix := trace.SpanKindProducer, "publish "
			if n%2 != 0 {
				kind, prefix = trace.SpanKindConsumer, "consume "
			}
			for i := range maxRoutes {
				key := spanRoute{strconv.Itoa(n), strconv.Itoa(i), kind}
				spec := cache.spec(key)
				config := trace.NewSpanStartConfig(spec.opts...)
				if spec.name != prefix+key.topic || config.SpanKind() != kind {
					t.Error(key)
					return
				}
			}
		})
	}
	wg.Wait()
	if len(cache.routes) != maxRoutes {
		t.Fatal(len(cache.routes))
	}
}
