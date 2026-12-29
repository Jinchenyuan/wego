// Run with go run ./example from the observe module.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"time"

	"github.com/Jinchenyuan/wego/pubsub"
	"github.com/Jinchenyuan/wego/pubsub/observe"
	"github.com/Jinchenyuan/wego/pubsub/stream/memory"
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
	svc, err := pubsub.New(pubsub.WithStream(stream), pubsub.WithObserver(registry), pubsub.WithGroupStats(0),
		pubsub.WithPublishMiddleware(tracing, logging), pubsub.WithConsumeMiddleware(tracing, logging))
	if err != nil {
		return err
	}
	done := make(chan struct{})
	svc.MustSubscribe(pubsub.Subscription{Topic: "orders", Group: "inventory", Handler: pubsub.HandlerFunc(func(context.Context, *pubsub.Delivery) error {
		close(done)
		return nil
	})})
	if err := svc.Start(ctx); err != nil {
		return err
	}
	defer svc.Stop(context.Background())
	if _, err := svc.Publish(ctx, "orders", pubsub.Message{Type: "created"}); err != nil {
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
