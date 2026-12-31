package messaging

import (
	"context"
	"time"
)

// DeliveryMode determines when the backend considers a delivery complete.
type DeliveryMode uint8

const (
	// AtLeastOnce requires settlement after processing and allows duplicates.
	AtLeastOnce DeliveryMode = iota
	// AtMostOnce completes consumption before handing messages to the caller.
	AtMostOnce
)

// ConsumerConfig contains only the fields needed to open a backend consumer.
// An empty Group requests an ungrouped subscription.
type ConsumerConfig struct {
	Topic        string
	Group        string
	Consumer     string
	DeliveryMode DeliveryMode
}

// Consumer receives at most limit messages per call. The limit must be
// positive. Each delivery has independent writable data and headers that
// the caller may retain after settlement. Receive must honor cancellation.
// Close must unblock Receive and be safe to call more than once.
type Consumer interface {
	Receive(ctx context.Context, limit int) ([]ReceivedMessage, error)
	Close(ctx context.Context) error
}

// LeaseProvider opts a consumer with LeaseExtension into automatic renewal
// for AtLeastOnce handlers. LeaseDuration must be positive and stable.
// Consumers without this interface can still support manual Extend calls.
type LeaseProvider interface {
	LeaseDuration() time.Duration
}

// BatchAcknowledger is an optional Consumer extension. All handles must
// belong to this consumer and retain their individual ownership checks.
type BatchAcknowledger interface {
	AckBatch(ctx context.Context, handles []Acknowledger) error
}
