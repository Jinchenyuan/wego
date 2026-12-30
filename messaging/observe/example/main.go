// Run with go run ./example from the observe module.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/observe"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	sdk "go.opentelemetry.io/otel/sdk/trace"
)

func main() {
	if err := run(); err != nil {
		panic(err)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := memory.New()
	if err != nil {
		return err
	}
	defer stream.Close(context.Background())
	provider := sdk.NewTracerProvider()
	defer provider.Shutdown(context.Background())
	registry := observe.NewRegistry()
	tracing := observe.Tracing(provider)
	logging := observe.Logging(slog.Default(), time.Second)
	svc, err := messaging.New(messaging.WithStream(stream), messaging.WithObserver(registry), messaging.WithGroupStats(0),
		messaging.WithPublishMiddleware(tracing, logging), messaging.WithConsumeMiddleware(tracing, logging))
	if err != nil {
		return err
	}
	done := make(chan struct{})
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "inventory", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error {
		close(done)
		return nil
	})})
	if err := svc.Start(ctx); err != nil {
		return err
	}
	defer svc.Stop(context.Background())
	if _, err := svc.Publish(ctx, "orders", messaging.Message{Type: "created"}); err != nil {
		return err
	}
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := svc.Stop(ctx); err != nil {
		return err
	}
	// Exercise the HTTP handler without opening a listening socket.
	w := httptest.NewRecorder()
	registry.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	fmt.Print(w.Body.String())
	return nil
}
