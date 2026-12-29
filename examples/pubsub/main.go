// Run from the repository root with go run ./examples/pubsub.
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/Jinchenyuan/wego"
	mesapubsub "github.com/Jinchenyuan/wego/integration/pubsub"
	"github.com/Jinchenyuan/wego/pubsub"
)

func main() {
	if err := run(); err != nil {
		panic(err)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	processed := make(chan string, 1)
	m, err := wego.New(mesapubsub.WithConfig(mesapubsub.Config{
		Backend: mesapubsub.Memory(),
		Metrics: true,
		Subscriptions: []pubsub.Subscription{{
			Topic: "orders.created", Group: "inventory",
			Handler: pubsub.HandlerFunc(func(_ context.Context, d *pubsub.Delivery) error {
				processed <- d.MessageID
				return nil
			}),
		}},
	}))
	if err != nil {
		return err
	}
	defer m.Shutdown(context.Background())
	service := mesapubsub.MustGet(m)
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	// Memory subscriptions only receive messages published after they open.
	for m.State() != wego.StateRunning {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	_, err = service.Publish(ctx, "orders.created", pubsub.Message{MessageID: "order-42", Data: []byte("created")})
	if err != nil {
		return err
	}
	select {
	case id := <-processed:
		fmt.Println("processed", id)
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := m.Shutdown(ctx); err != nil {
		return err
	}
	return <-done
}
