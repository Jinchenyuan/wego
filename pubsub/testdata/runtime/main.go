// Run with go run ./testdata/runtime from the pubsub module.
package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Jinchenyuan/wego/pubsub"
	"github.com/Jinchenyuan/wego/pubsub/stream/memory"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := memory.New()
	if err != nil {
		panic(err)
	}
	defer stream.Close(ctx)
	svc, err := pubsub.New(
		pubsub.WithStream(stream),
		pubsub.WithHandlerTimeout(time.Second),
		pubsub.WithRetryPolicy(pubsub.RetryPolicy{MaxDeliver: 2}),
		pubsub.WithErrorHandler(func(e pubsub.RuntimeError) {
			fmt.Printf("%s %s attempt=%d: %v\n", e.Operation, e.MessageID, e.Attempt, e.Err)
		}),
	)
	if err != nil {
		panic(err)
	}
	done := make(chan struct{})
	svc.MustSubscribe(pubsub.Subscription{
		Topic: "orders.created", Group: "inventory", Concurrency: 2,
		Handler: pubsub.HandlerFunc(func(ctx context.Context, d *pubsub.Delivery) error {
			if d.Attempt == 1 {
				return errors.New("inventory busy")
			}
			fmt.Printf("processed %s attempt=%d\n", d.MessageID, d.Attempt)
			close(done)
			return nil
		}),
	})
	if err := svc.Start(ctx); err != nil {
		panic(err)
	}
	_, err = svc.Publish(ctx, "orders.created", pubsub.Message{
		MessageID: "order-1", Type: "created",
	})
	if err != nil {
		svc.Stop(ctx)
		panic(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
	// Stop waits for the last handler and its acknowledgement.
	if err := svc.Stop(ctx); err != nil {
		panic(err)
	}
}
