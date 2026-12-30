package messaging

import "context"

// Stream is owned by the application. Implementations must be safe for
// concurrent use and report stable capabilities without performing I/O.
type Stream interface {
	Publisher
	Subscriber
	Capabilities() Capabilities
}

// Publisher accepts a message with a populated MessageID and returns that
// same ID on success. The backend owns the supplied payload and headers.
type Publisher interface {
	Publish(ctx context.Context, topic string, msg Message) (string, error)
}

// Subscriber opens a consumer for a single subscription. The caller owns
// the returned consumer. A backend never invokes application handlers.
type Subscriber interface {
	Subscribe(ctx context.Context, cfg ConsumerConfig) (Consumer, error)
}

// BatchPublisher is an optional Stream extension. Successful calls return
// one message ID per input in the same order.
type BatchPublisher interface {
	PublishBatch(ctx context.Context, topic string, messages []Message) ([]string, error)
}

// HealthChecker is an optional Stream extension for connectivity checks.
type HealthChecker interface {
	Ping(ctx context.Context) error
}
