package messaging

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Handler processes the application view of a delivery. Settlement belongs
// to the consumer runtime. Handlers must tolerate duplicate AtLeastOnce calls.
type Handler interface {
	Handle(context.Context, *Delivery) error
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(context.Context, *Delivery) error

func (f HandlerFunc) Handle(ctx context.Context, delivery *Delivery) error {
	return f(ctx, delivery)
}

// RetryPolicy counts the initial delivery in MaxDeliver. With only Backoff
// set, each delay adds one retry. An empty policy on a subscription inherits
// the service default. Set MaxDeliver to one to disable retries explicitly.
type RetryPolicy struct {
	MaxDeliver int
	Backoff    []time.Duration
}

func (p RetryPolicy) clone() RetryPolicy {
	p.Backoff = slices.Clone(p.Backoff)
	return p
}

func (p RetryPolicy) resolve(mode DeliveryMode, caps Capabilities) (RetryPolicy, error) {
	if p.MaxDeliver == 0 {
		p.MaxDeliver = 1 + len(p.Backoff)
	}
	if p.MaxDeliver < 1 || len(p.Backoff) >= p.MaxDeliver {
		return RetryPolicy{}, ErrInvalidRetryPolicy
	}
	if mode == AtMostOnce && p.MaxDeliver > 1 {
		return RetryPolicy{}, unsupported("retry in at-most-once mode")
	}
	for _, delay := range p.Backoff {
		if delay < 0 {
			return RetryPolicy{}, ErrInvalidRetryPolicy
		}
		if delay > 0 && !caps.DelayedRetry {
			return RetryPolicy{}, unsupported("delayed retry")
		}
	}
	return p, nil
}

// Subscription registers one handler per normalized (Topic, Group) pair.
// Concurrency defaults to one. DeadLetter opts in to dead-letter handling.
type Subscription struct {
	Topic       string
	Group       string
	Consumer    string
	Concurrency int
	Handler     Handler
	Retry       RetryPolicy
	DeadLetter  bool
}

type subscriptionKey struct {
	topic string
	group string
}

func normalize(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func (sub Subscription) prepare(o options, caps Capabilities) (Subscription, error) {
	sub.Topic = normalize(sub.Topic)
	sub.Group = normalize(sub.Group)
	sub.Consumer = strings.TrimSpace(sub.Consumer)
	if sub.Topic == "" {
		return Subscription{}, fmt.Errorf("%w: %w", ErrInvalidSubscription, ErrInvalidTopic)
	}
	if isNil(sub.Handler) {
		return Subscription{}, fmt.Errorf("%w: %w", ErrInvalidSubscription, ErrHandlerRequired)
	}
	if sub.Concurrency < 0 {
		return Subscription{}, fmt.Errorf("%w: negative concurrency", ErrInvalidSubscription)
	}
	if sub.Concurrency == 0 {
		sub.Concurrency = 1
	}
	if sub.Group != "" && !caps.ConsumerGroups {
		return Subscription{}, unsupported("consumer groups")
	}
	if sub.DeadLetter && (o.mode == AtMostOnce || !caps.DeadLetter) {
		return Subscription{}, unsupported("dead letter")
	}
	if sub.Retry.MaxDeliver == 0 && len(sub.Retry.Backoff) == 0 {
		sub.Retry = o.retry
	} else {
		policy, err := sub.Retry.resolve(o.mode, caps)
		if err != nil {
			return Subscription{}, err
		}
		sub.Retry = policy.clone()
	}
	return sub, nil
}
