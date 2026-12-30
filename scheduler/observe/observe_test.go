package observe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTracingRetry(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("baggage=%t", enabled), func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			defer provider.Shutdown(context.Background())
			var logs bytes.Buffer
			logging := Logging(slog.New(slog.NewJSONHandler(&logs, nil)), time.Nanosecond)
			tracing := Tracing(provider, WithBaggage(enabled))
			store, err := memory.New()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close(t.Context())
			producer, err := scheduler.New(scheduler.WithStore(store), scheduler.WithProducerOnly(true), scheduler.WithScheduleMiddleware(tracing, logging))
			if err != nil {
				t.Fatal(err)
			}
			worker, err := scheduler.New(scheduler.WithStore(store), scheduler.WithExecuteMiddleware(tracing, logging), scheduler.WithErrorHandler(func(scheduler.RuntimeError) {}))
			if err != nil {
				t.Fatal(err)
			}
			bg, err := baggage.Parse("tenant=private-tenant")
			if err != nil {
				t.Fatal(err)
			}
			ctx, parent := provider.Tracer("app").Start(baggage.ContextWithBaggage(t.Context(), bg), "request")
			defer parent.End()
			headers := map[string]string{"Traceparent": "stale", "baggage": "stale=1", "tracestate": "stale", "custom": "private-header"}
			task, err := producer.Schedule(ctx, scheduler.TaskSpec{Type: "expire", Key: "private-key", Payload: []byte("private-payload"), Headers: headers, RunAt: time.Now(), Retry: scheduler.RetryPolicy{MaxAttempts: 2, Backoff: []time.Duration{0}}})
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if enabled {
				want = bg.String()
			}
			if task.Headers["traceparent"] == "" || task.Headers["Traceparent"] != "" || task.Headers["tracestate"] != "" || task.Headers["baggage"] != want || task.Headers["custom"] != "private-header" || headers["Traceparent"] != "stale" || headers["baggage"] != "stale=1" {
				t.Fatal(task.Headers, headers)
			}
			done := make(chan struct{})
			worker.MustHandle("expire", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
				if !trace.SpanContextFromContext(ctx).IsValid() || baggage.FromContext(ctx).String() != want {
					t.Error("missing span or incorrect baggage")
				}
				if task.Attempt == 1 {
					return errors.New("private-error")
				}
				close(done)
				return nil
			}))
			if err = worker.Start(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("retry timeout")
			}
			if err = worker.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			spans := rec.Ended()
			if len(spans) != 3 || spans[0].SpanKind() != trace.SpanKindProducer || spans[0].Parent().SpanID() != parent.SpanContext().SpanID() {
				t.Fatal(spans)
			}
			seen := map[trace.TraceID]bool{parent.SpanContext().TraceID(): true}
			for i, span := range spans[1:] {
				sc := span.SpanContext()
				if span.SpanKind() != trace.SpanKindConsumer || span.Parent().IsValid() || seen[sc.TraceID()] || len(span.Links()) != 1 || span.Links()[0].SpanContext.SpanID() != spans[0].SpanContext().SpanID() {
					t.Fatal(span.Name(), span.Links())
				}
				seen[sc.TraceID()] = true
				if (span.Status().Code == codes.Error) != (i == 0) || !strings.Contains(logs.String(), sc.TraceID().String()) || !strings.Contains(logs.String(), sc.SpanID().String()) {
					t.Fatal(span.Status(), logs.String())
				}
			}
			for _, span := range spans {
				if strings.Contains(fmt.Sprint(span.Attributes(), span.Status(), span.Events()), "private-") {
					t.Fatal(span.Name())
				}
			}
			if strings.Contains(logs.String(), "private-") || strings.Count(logs.String(), "Scheduler completed") != 3 {
				t.Fatal(logs.String())
			}
		})
	}
}

func TestLogFailuresOnly(t *testing.T) {
	var logs bytes.Buffer
	_, finish, _ := Logging(slog.New(slog.NewTextHandler(&logs, nil)), 0)(t.Context(), scheduler.OperationInfo{TaskID: "abc"})
	finish(scheduler.Result{Duration: time.Hour})
	if logs.Len() != 0 {
		t.Fatal(logs.String())
	}
	finish(scheduler.Result{Err: scheduler.ErrMiddlewarePanic})
	if !strings.Contains(logs.String(), "result=panic") || !strings.Contains(logs.String(), "task_id=abc") {
		t.Fatal(logs.String())
	}
}

func TestRegistry(t *testing.T) {
	r := NewRegistry()
	for _, e := range []scheduler.Event{
		{Kind: scheduler.EventSchedule, TaskType: "job", Duration: time.Second},
		{Kind: scheduler.EventClaim, Count: 3},
		{Kind: scheduler.EventExecutionStart, TaskType: "job", Delay: 2 * time.Second},
		{Kind: scheduler.EventLeaseExtension, TaskType: "job", Err: scheduler.ErrLeaseLost},
		{Kind: scheduler.EventRuntimeError, TaskType: "job", Operation: "extend", Err: scheduler.ErrLeaseLost},
		{Kind: scheduler.EventExecutionEnd, TaskType: "job", Duration: time.Second, Err: errors.Join(context.Canceled, scheduler.ErrLeaseLost)},
		{Kind: scheduler.EventSettlement, TaskType: "job", Operation: "retry"},
		{Kind: scheduler.EventSettlement, TaskType: "job", Operation: "fail"},
		{Kind: scheduler.EventStoreStats, Stats: scheduler.StoreStats{Pending: 5, Due: 3, Scheduled: 2, Running: 2, Expired: 1, OldestDueDelay: time.Minute}},
		{Kind: scheduler.EventStoreStats, Err: errors.New("private")},
	} {
		e.Service, e.Namespace = "svc", "orders"
		r.Observe(e)
	}
	snapshot := r.Snapshot()
	const job = `,task_type="job"`
	const ok = `,result="ok"`
	for metric, want := range map[string]float64{
		"scheduled_total" + job + ok: 1, "schedule_duration_seconds_sum" + job + ok: 1, "claimed_tasks_total" + ok: 3,
		"in_flight" + job: 0, "execution_delay_seconds_sum" + job: 2, "lease_lost_total" + job: 1,
		"executions_total" + job + `,result="lease_lost"`:                        1,
		"runtime_errors_total" + job + `,operation="extend",result="lease_lost"`: 1,
		"retries_total" + job: 1, "failures_total" + job: 1,
		"store_pending": 5, "store_running": 2, "store_oldest_due_delay_seconds": 60, "stats_collection_errors_total": 1,
	} {
		name, labels, _ := strings.Cut(metric, ",")
		key := "wego_scheduler_" + name + `{service="svc",namespace="orders"`
		if labels != "" {
			key += "," + labels
		}
		if val, exists := snapshot[key+"}"]; !exists || val != want {
			t.Error(metric, val, exists)
		}
	}
	clear(snapshot)
	r.Observe(scheduler.Event{Kind: scheduler.EventSchedule, TaskType: "a\"\\\nb", Err: errors.New("private")})
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()
	if !strings.Contains(body, `task_type="a\"\\\nb"`) || strings.Contains(body, "private") || !strings.Contains(body, "store_pending") {
		t.Fatal(body)
	}
}

func TestBoundedConcurrentMetrics(t *testing.T) {
	r := NewRegistry()
	var group sync.WaitGroup
	for i := range 4 {
		group.Go(func() {
			for j := range maxLabels {
				e := scheduler.Event{Kind: scheduler.EventExecutionStart, TaskType: strconv.Itoa(i*maxLabels + j)}
				r.Observe(e)
				e.Kind = scheduler.EventExecutionEnd
				r.Observe(e)
			}
		})
	}
	r.Observe(scheduler.Event{Kind: scheduler.EventSchedule, TaskType: strings.Repeat("a", 129)})
	r.Snapshot()
	group.Wait()
	if len(r.keys) >= maxLabels {
		t.Fatal(len(r.keys))
	}
	var total float64
	for key, value := range r.Snapshot() {
		if strings.Contains(key, "in_flight") && value != 0 {
			t.Fatal(key, value)
		}
		if strings.Contains(key, "executions_total") {
			total += value
		}
		if strings.Contains(key, strings.Repeat("a", 129)) {
			t.Fatal(key)
		}
	}
	if total != 4*maxLabels {
		t.Fatal(total)
	}
}
