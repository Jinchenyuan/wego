// This example is built from a separate module by TestStandaloneModule.
package main

import (
	"context"
	"fmt"

	"github.com/Jinchenyuan/wego/pubsub"
)

type exampleStream struct{}

func (exampleStream) Capabilities() pubsub.Capabilities {
	return pubsub.Capabilities{AtLeastOnce: true, ConsumerGroups: true}
}

func (exampleStream) Publish(_ context.Context, topic string, msg pubsub.Message) (string, error) {
	fmt.Printf("%s %s %x\n", topic, msg.MessageID, msg.Data)
	return msg.MessageID, nil
}

func (exampleStream) Subscribe(context.Context, pubsub.ConsumerConfig) (pubsub.Consumer, error) {
	panic("registration should not start a consumer")
}

func main() {
	svc, err := pubsub.New(pubsub.WithStream(exampleStream{}))
	if err != nil {
		panic(err)
	}
	svc.MustSubscribe(pubsub.Subscription{
		Topic: "Orders", Group: "billing",
		Handler: pubsub.HandlerFunc(func(context.Context, *pubsub.Delivery) error {
			panic("no runtime is running")
		}),
	})
	id, err := svc.Publish(context.Background(), "Orders", pubsub.Message{
		MessageID: "order-1", Data: []byte{0xff, 0, 0x80},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(id, len(svc.Subscriptions()))
}
