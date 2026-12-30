// Run the publisher and the consumer separately against a dedicated Redis.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	redisstream "github.com/Jinchenyuan/wego/messaging/stream/redis"
	"github.com/redis/go-redis/v9"
)

func main() {
	addr := os.Getenv("WEGO_REDIS_ADDR")
	if addr == "" || len(os.Args) != 2 {
		panic("set WEGO_REDIS_ADDR and run with publish, consume, schedule, fail or deadletters")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})
	defer client.Close()
	stream, err := redisstream.New(client, redisstream.WithPrefix("wego:example:orders:v1"))
	if err != nil {
		panic(err)
	}
	svc, err := messaging.New(messaging.WithStream(stream), messaging.WithHandlerTimeout(5*time.Second))
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch os.Args[1] {
	case "publish":
		id, err := svc.Publish(ctx, "orders.created", messaging.Message{
			Key: "order-42", Type: "created", Data: []byte{0xff, 0, 0x80},
		})
		if err != nil {
			panic(err)
		}
		fmt.Println("published", id)
	case "schedule":
		c, err := stream.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders.created", Group: "inventory"})
		if err != nil {
			panic(err)
		}
		defer c.Close(context.Background())
		batch, err := c.Receive(ctx, 1)
		if err != nil {
			panic(err)
		}
		if err := batch[0].Ack.Retry(ctx, 5*time.Second); err != nil {
			panic(err)
		}
		fmt.Println("scheduled", batch[0].Delivery.MessageID)
	case "deadletters":
		page, err := stream.DeadLetters(ctx, "orders.created", "inventory", "", 20)
		if err != nil {
			panic(err)
		}
		for _, item := range page {
			d := item.Delivery
			fmt.Printf("dead letter %s attempt=%d data=%x reason=%q\n", d.MessageID, d.Attempt, d.Data, item.Reason)
		}
	case "consume", "fail":
		fail := os.Args[1] == "fail"
		svc.MustSubscribe(messaging.Subscription{
			Topic: "orders.created", Group: "inventory",
			DeadLetter: fail,
			Retry:      messaging.RetryPolicy{MaxDeliver: 2, Backoff: []time.Duration{250 * time.Millisecond}},
			Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
				fmt.Printf("received %s attempt=%d data=%x\n", d.MessageID, d.Attempt, d.Data)
				if fail {
					if d.Attempt >= 2 {
						cancel() // drain the final dead-letter operation
					}
					return errors.New("inventory unavailable")
				}
				// Stop reading after the first success. The runtime drains its Ack.
				cancel()
				return nil
			}),
		})
		if err := svc.Start(ctx); err != nil {
			panic(err)
		}
		if err := svc.Wait(context.Background()); err != nil {
			panic(err)
		}
		if ctx.Err() == context.DeadlineExceeded {
			panic("no event received within 10 seconds")
		}
	default:
		panic("expected publish, consume, schedule, fail or deadletters")
	}
}
