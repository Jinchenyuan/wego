package messaging

import "fmt"

// Capabilities describes backend guarantees. Durability is independent
// of delivery mode. Optional interfaces are checked on their owning objects.
type Capabilities struct {
	Durable         bool
	ConsumerGroups  bool
	AtLeastOnce     bool
	AtMostOnce      bool
	BatchPublish    bool
	BatchAck        bool
	DelayedRetry    bool
	DeadLetter      bool
	LeaseExtension  bool
	OrderedDelivery bool
}

func unsupported(feature string) error {
	return fmt.Errorf("%w: %s", ErrUnsupportedCapability, feature)
}

func (c Capabilities) validateMode(mode DeliveryMode) error {
	switch mode {
	case AtLeastOnce:
		if !c.AtLeastOnce {
			return unsupported("at least once")
		}
	case AtMostOnce:
		if !c.AtMostOnce {
			return unsupported("at most once")
		}
	default:
		return ErrInvalidDeliveryMode
	}
	return nil
}

// ValidateConsumer checks the consumer returned by Stream.Subscribe.
func (c Capabilities) ValidateConsumer(consumer Consumer) error {
	if isNil(consumer) {
		return ErrInvalidConsumer
	}
	if _, ok := consumer.(BatchAcknowledger); c.BatchAck && !ok {
		return unsupported("consumer does not implement BatchAcknowledger")
	}
	return nil
}

// ValidateDelivery checks a received message before invoking its handler.
func (c Capabilities) ValidateDelivery(mode DeliveryMode, msg ReceivedMessage) error {
	if err := c.validateMode(mode); err != nil {
		return err
	}
	if err := msg.Delivery.Validate(); err != nil {
		return err
	}
	if mode == AtLeastOnce {
		if isNil(msg.Ack) {
			return fmt.Errorf("%w: missing acknowledgement handle", ErrInvalidDelivery)
		}
		if _, ok := msg.Ack.(LeaseExtender); c.LeaseExtension && !ok {
			return unsupported("acknowledgement handle does not implement LeaseExtender")
		}
	}
	return nil
}
