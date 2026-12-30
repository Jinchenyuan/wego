package messaging

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Delivery is the handler's view of a message. EntryID identifies a backend
// record and may change on retry. Attempt starts at one and increases with
// each delivery to the same group. PublishedAt records the original publish.
type Delivery struct {
	Message
	EntryID     string
	Topic       string
	Group       string
	Consumer    string
	Attempt     int
	PublishedAt time.Time
}

// Validate checks the message and its delivery metadata. A delivered message
// must already have a stable ID, including on its first attempt.
func (d Delivery) Validate() error {
	if d.MessageID == "" || d.Attempt < 1 || d.PublishedAt.IsZero() || strings.TrimSpace(d.Topic) == "" {
		return ErrInvalidDelivery
	}
	if err := d.Message.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDelivery, err)
	}
	return nil
}

// Clone copies the payload and headers as well as the delivery metadata.
func (d Delivery) Clone() Delivery {
	d.Message = d.Message.Clone()
	return d
}

// ReceivedMessage is returned by a Consumer. Only Delivery goes to handlers.
// AtLeastOnce requires a live Ack handle. AtMostOnce allows a nil handle.
type ReceivedMessage struct {
	Delivery Delivery
	Ack      Acknowledger
}

// Acknowledger binds terminal operations to a specific delivery and owner.
// The backend must reject stale owners and allow only one successful
// transition, including concurrent calls. Retry targets the same group and
// preserves MessageID, PublishedAt and the original bytes. A zero delay asks
// for immediate retry. Unsupported operations return ErrUnsupportedCapability.
type Acknowledger interface {
	Ack(ctx context.Context) error
	Retry(ctx context.Context, delay time.Duration) error
	DeadLetter(ctx context.Context, reason string) error
}

// LeaseExtender protects an outstanding delivery for at least duration from
// now, without incrementing Attempt or settling the delivery. The handle must
// still own the delivery. Duration must be positive.
type LeaseExtender interface {
	Extend(ctx context.Context, duration time.Duration) error
}
