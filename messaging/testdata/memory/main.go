// Run with go run ./testdata/memory from the messaging module.
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := memory.New(memory.WithCapacity(1024))
	if err != nil {
		panic(err)
	}
	defer stream.Close(ctx)
	svc, err := messaging.New(messaging.WithStream(stream))
	if err != nil {
		panic(err)
	}
	c, err := stream.Subscribe(ctx, messaging.ConsumerConfig{
		Topic: "orders.created", Group: "inventory", Consumer: "worker-1",
	})
	if err != nil {
		panic(err)
	}
	defer c.Close(ctx)

	_, err = svc.Publish(ctx, "orders.created", messaging.Message{
		MessageID: "order-1", Data: []byte{0xff, 0, 0x80},
	})
	if err != nil {
		panic(err)
	}
	for {
		batch, err := c.Receive(ctx, 1)
		if err != nil {
			panic(err)
		}
		m := batch[0]
		d := m.Delivery
		fmt.Printf("%s %s %x attempt=%d\n", d.Group, d.MessageID, d.Data, d.Attempt)
		// Simulate one transient failure and retry within inventory.
		if d.Attempt == 1 {
			if err := m.Ack.Retry(ctx, 0); err != nil {
				panic(err)
			}
			continue
		}
		if err := m.Ack.Ack(ctx); err != nil {
			panic(err)
		}
		return
	}
}
