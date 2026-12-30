// This example is built from a separate module by TestStandaloneModule.
package main

import (
	"context"
	"fmt"

	"github.com/Jinchenyuan/wego/messaging"
)

type exampleStream struct{}

func (exampleStream) Capabilities() messaging.Capabilities {
	return messaging.Capabilities{AtLeastOnce: true, ConsumerGroups: true}
}

func (exampleStream) Publish(_ context.Context, topic string, msg messaging.Message) (string, error) {
	fmt.Printf("%s %s %x\n", topic, msg.MessageID, msg.Data)
	return msg.MessageID, nil
}

func (exampleStream) Subscribe(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error) {
	panic("registration should not start a consumer")
}

func main() {
	svc, err := messaging.New(messaging.WithStream(exampleStream{}))
	if err != nil {
		panic(err)
	}
	svc.MustSubscribe(messaging.Subscription{
		Topic: "Orders", Group: "billing",
		Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error {
			panic("no runtime is running")
		}),
	})
	id, err := svc.Publish(context.Background(), "Orders", messaging.Message{
		MessageID: "order-1", Data: []byte{0xff, 0, 0x80},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(id, len(svc.Subscriptions()))
}
