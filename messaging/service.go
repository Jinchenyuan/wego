package messaging

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
)

// Service publishes messages and runs subscriptions. Use New to create
// one. Its methods are safe to call concurrently.
type Service struct {
	opts     options
	caps     Capabilities
	borrowed ownership.Publish[Message]

	mu   sync.RWMutex
	keys map[subscriptionKey]struct{}
	subs []Subscription
	run  *consumerRuntime
}

// New validates the final options without opening consumers or starting workers.
func New(opts ...Option) (*Service, error) {
	o := options{name: "messaging"}
	for _, opt := range opts {
		if opt == nil {
			return nil, ErrInvalidOption
		}
		opt(&o)
	}
	if isNil(o.stream) {
		return nil, ErrStreamRequired
	}
	if o.name == "" {
		return nil, fmt.Errorf("%w: empty name", ErrInvalidOption)
	}
	if o.handlerTimeout < 0 {
		return nil, fmt.Errorf("%w: negative handler timeout", ErrInvalidOption)
	}
	for _, chain := range [][]Middleware{o.publish, o.consume} {
		for _, m := range chain {
			if m == nil {
				return nil, fmt.Errorf("%w: nil middleware", ErrInvalidOption)
			}
		}
	}
	if o.statsInterval < 0 {
		return nil, fmt.Errorf("%w: negative group stats interval", ErrInvalidOption)
	}
	for _, observer := range o.additional {
		if isNil(observer) {
			return nil, fmt.Errorf("%w: nil additional observer", ErrInvalidOption)
		}
	}
	if o.observer == nil && len(o.additional) > 0 {
		o.observer, o.additional = o.additional[0], o.additional[1:]
	}
	if (o.observer != nil || o.statsInterval > 0) && isNil(o.observer) {
		return nil, fmt.Errorf("%w: missing observer", ErrInvalidOption)
	}
	if _, ok := o.stream.(StatsProvider); o.statsInterval > 0 && !ok {
		return nil, unsupported("stream does not implement StatsProvider")
	}
	caps := o.stream.Capabilities()
	if err := caps.validateMode(o.mode); err != nil {
		return nil, err
	}
	if _, ok := o.stream.(BatchPublisher); caps.BatchPublish && !ok {
		return nil, unsupported("stream does not implement BatchPublisher")
	}
	retry, err := o.retry.resolve(o.mode, caps)
	if err != nil {
		return nil, err
	}
	o.retry = retry
	return &Service{opts: o, caps: caps, borrowed: ownership.Bind[Message](o.stream), keys: make(map[subscriptionKey]struct{})}, nil
}

// Name returns the configured service name.
func (s *Service) Name() string { return s.opts.name }

// Publish makes one attempt and returns the stable MessageID. The caller
// retains ownership of msg and may reuse its data after Publish returns.
// Supply an ID before publishing if it must survive an ambiguous failure.
func (s *Service) Publish(ctx context.Context, topic string, msg Message) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	topic = normalize(topic)
	if topic == "" {
		return "", ErrInvalidTopic
	}
	if err := msg.Validate(); err != nil {
		return "", err
	}
	if msg.MessageID == "" {
		msg.MessageID = rand.Text()
	}
	if len(s.opts.publish) == 0 && s.opts.observer == nil {
		return s.publish(ctx, topic, msg)
	}
	op := operation{start: time.Now()}
	var id string
	var err error
	if len(s.opts.publish) > 0 {
		msg.Headers = maps.Clone(msg.Headers)
		if msg.Headers == nil {
			msg.Headers = make(map[string]string)
		}
		op.info = OperationInfo{Operation: "publish", Service: s.opts.name, Topic: topic, MessageID: msg.MessageID, Headers: msg.Headers}
		ctx, err = op.enter(ctx, s.opts.publish)
	}
	if err == nil {
		id, err = s.publish(ctx, topic, msg)
	}
	elapsed := time.Since(op.start)
	s.opts.emit(Event{Kind: EventPublish, Topic: topic, Err: err, Duration: elapsed})
	op.finish(&s.opts, Result{Err: err, Duration: elapsed})
	return id, err
}

func (s *Service) publish(ctx context.Context, topic string, msg Message) (string, error) {
	var id string
	var err error
	if s.borrowed != nil {
		id, err = s.borrowed(ctx, topic, msg, len(s.opts.publish) > 0)
	} else {
		// A public Publisher may retain both fields. Middleware already
		// received a private headers map, even when the caller supplied nil.
		if len(s.opts.publish) == 0 {
			msg.Headers = maps.Clone(msg.Headers)
		}
		msg.Data = slices.Clone(msg.Data)
		id, err = s.opts.stream.Publish(ctx, topic, msg)
	}
	if err != nil {
		return "", err
	}
	if id != msg.MessageID {
		return "", ErrMessageIDMismatch
	}
	return id, nil
}

// Subscribe validates and stores a registration. It does not open a consumer.
func (s *Service) Subscribe(sub Subscription) error {
	sub, err := sub.prepare(s.opts, s.caps)
	if err != nil {
		return err
	}
	key := subscriptionKey{sub.Topic, sub.Group}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		return ErrRuntimeStarted
	}
	if _, exists := s.keys[key]; exists {
		return fmt.Errorf("%w: topic %q group %q", ErrDuplicateSubscription, sub.Topic, sub.Group)
	}
	s.keys[key] = struct{}{}
	s.subs = append(s.subs, sub)
	return nil
}

// MustSubscribe panics on invalid or duplicate registrations.
func (s *Service) MustSubscribe(sub Subscription) {
	if err := s.Subscribe(sub); err != nil {
		panic(err)
	}
}

// Subscriptions returns a snapshot in registration order. Handlers are shared.
func (s *Service) Subscriptions() []Subscription {
	s.mu.RLock()
	defer s.mu.RUnlock()
	subs := slices.Clone(s.subs)
	for i := range subs {
		subs[i].Retry = subs[i].Retry.clone()
	}
	return subs
}
