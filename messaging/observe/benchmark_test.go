package observe

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	sdk "go.opentelemetry.io/otel/sdk/trace"
)

// Measure the hot path with the same stream and message across configurations.
// The SDK records all spans without an exporter. No periodic sampling is timed.
func BenchmarkObserve(b *testing.B) {
	for _, consume := range []bool{false, true} {
		path := "Publish"
		if consume {
			path = "PublishConsume"
		}
		for _, mode := range []string{"Baseline", "Metrics", "Tracing", "All"} {
			b.Run(path+"/"+mode, func(b *testing.B) {
				stream, err := memory.New()
				check(b, err)
				defer stream.Close(b.Context())
				opts := []messaging.Option{messaging.WithStream(stream)}
				if mode == "Metrics" || mode == "All" {
					opts = append(opts, messaging.WithObserver(NewRegistry()))
				}
				if mode == "Tracing" || mode == "All" {
					provider := sdk.NewTracerProvider(sdk.WithSampler(sdk.AlwaysSample()))
					defer provider.Shutdown(b.Context())
					chain := []messaging.Middleware{Tracing(provider)}
					if mode == "All" {
						chain = append(chain, Logging(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second))
					}
					opts = append(opts, messaging.WithPublishMiddleware(chain...), messaging.WithConsumeMiddleware(chain...))
				}
				svc, err := messaging.New(opts...)
				check(b, err)
				ctx := b.Context()
				done := make(chan struct{}, 1)
				if consume {
					svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error {
						done <- struct{}{}
						return nil
					})})
					check(b, svc.Start(ctx))
				}
				msg := messaging.Message{MessageID: "event", Data: make([]byte, 128)}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := svc.Publish(ctx, "orders", msg); err != nil {
						b.Fatal(err)
					}
					if consume {
						<-done
					}
				}
				check(b, svc.Stop(ctx))
			})
		}
	}
}
