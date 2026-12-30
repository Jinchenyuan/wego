// Run with go run ./example from the observe module.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/observe"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func main() {
	if err := run(); err != nil {
		panic(err)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store, err := memory.New()
	if err != nil {
		return err
	}
	defer store.Close(context.Background())

	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.Background())
	registry := observe.NewRegistry()
	tracing := observe.Tracing(provider)
	logging := observe.Logging(slog.Default(), time.Second)
	svc, err := scheduler.New(
		scheduler.WithStore(store),
		scheduler.WithObserver(registry),
		scheduler.WithScheduleMiddleware(tracing, logging),
		scheduler.WithExecuteMiddleware(tracing, logging),
	)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	svc.MustHandle("order.expire", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
		fmt.Println("attempt", task.Attempt, "trace", trace.SpanContextFromContext(ctx).TraceID())
		close(done)
		return nil
	}))
	task, err := svc.Schedule(ctx, scheduler.TaskSpec{Key: "order-42", Type: "order.expire", RunAt: time.Now()})
	if err != nil {
		return err
	}
	fmt.Println("producer", task.Headers["traceparent"])
	if err := svc.Start(ctx); err != nil {
		return err
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
	if err := svc.Stop(context.Background()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Scrape local metrics without opening a listening socket.
	w := httptest.NewRecorder()
	registry.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	fmt.Print(w.Body.String())
	return nil
}
