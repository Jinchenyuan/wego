// Package messaging registers standalone Messaging services with Mesa.
package messaging

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/observe"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
)

// Backend separates configuration checks from binding to live resources.
// Validate returns a stream for capability and interface checks only. It must
// not open clients or start workers. Open runs once per Mesa after validation.
type Backend struct {
	Validate func(hasResource func(string) bool) (messaging.Stream, error)
	Open     func(*wego.Mesa) (messaging.Stream, error)
}

// Memory creates a fresh queue owned by each Mesa.
func Memory(opts ...memory.Option) Backend {
	opts = slices.Clone(opts)
	return Backend{
		Validate: func(func(string) bool) (messaging.Stream, error) {
			return memory.New(opts...)
		},
		Open: func(m *wego.Mesa) (messaging.Stream, error) {
			stream, err := memory.New(opts...)
			if err != nil {
				return nil, err
			}
			closeStream := func() error { return stream.Close(context.Background()) }
			if err := m.OnCleanup(closeStream); err != nil {
				return nil, errors.Join(err, closeStream())
			}
			return stream, nil
		},
	}
}

// FromStream borrows stream. Its owner closes it after Mesa shuts down.
func FromStream(stream messaging.Stream) Backend {
	return Backend{
		Validate: func(func(string) bool) (messaging.Stream, error) { return stream, nil },
		Open:     func(*wego.Mesa) (messaging.Stream, error) { return stream, nil },
	}
}

// Config registers one component. Backend and nonempty Name override native
// options. Metrics and Tracing are opt-in and belong to this Mesa instance.
type Config struct {
	Name          string
	Backend       Backend
	Options       []messaging.Option
	Subscriptions []messaging.Subscription
	Metrics       bool
	Tracing       bool
}

// WithConfig snapshots configuration. Handlers and caller-owned streams are shared.
func WithConfig(cfg Config) wego.Options {
	cfg.Options = slices.Clone(cfg.Options)
	cfg.Subscriptions = slices.Clone(cfg.Subscriptions)
	for i := range cfg.Subscriptions {
		policy := &cfg.Subscriptions[i].Retry
		policy.Backoff = slices.Clone(policy.Backoff)
	}
	return wego.WithComponentFactory(wego.ComponentFactory{
		Validate: cfg.validate,
		New: func(m *wego.Mesa) (wego.Component, error) {
			stream, err := cfg.Backend.Open(m)
			if err != nil {
				return nil, err
			}
			return cfg.build(m, stream)
		},
	})
}

func (cfg Config) validate(has func(string) bool) error {
	if cfg.Backend.Validate == nil || cfg.Backend.Open == nil {
		return errors.Join(&wego.ConfigError{Field: "components.messaging.backend", Message: "is required"}, messaging.ErrStreamRequired)
	}
	stream, err := cfg.Backend.Validate(has)
	if err != nil {
		return errors.Join(&wego.ConfigError{Field: "components.messaging.backend", Message: "invalid backend or missing resource"}, err)
	}
	if _, err := cfg.build(nil, stream); err != nil {
		return errors.Join(&wego.ConfigError{Field: "components.messaging", Message: "invalid options or subscriptions"}, err)
	}
	return nil
}

// build uses the same native validation for preflight and live assembly.
// Neither construction nor registration calls Stream.Subscribe.
func (cfg Config) build(m *wego.Mesa, stream messaging.Stream) (*messaging.Service, error) {
	opts := make([]messaging.Option, 0, len(cfg.Options)+5)
	if cfg.Tracing && m != nil {
		tracing := observe.Tracing(m.Telemetry.TracerProvider())
		opts = append(opts, messaging.WithPublishMiddleware(tracing), messaging.WithConsumeMiddleware(tracing))
	}
	opts = append(opts, cfg.Options...)
	opts = append(opts, messaging.WithStream(stream))
	if cfg.Name != "" {
		opts = append(opts, messaging.WithName(cfg.Name))
	}
	if cfg.Metrics {
		registry := observe.NewRegistry()
		opts = append(opts, messaging.WithAdditionalObserver(registry))
		if m != nil {
			m.Metrics.RegisterCollector(registry)
		}
	}
	svc, err := messaging.New(opts...)
	if err != nil {
		return nil, err
	}
	for i, sub := range cfg.Subscriptions {
		if err := svc.Subscribe(sub); err != nil {
			return nil, fmt.Errorf("subscriptions[%d]: %w", i, err)
		}
	}
	return svc, nil
}

// Get borrows the default service or the named service.
func Get(m *wego.Mesa, name ...string) (*messaging.Service, bool) {
	return wego.GetComponentAs[*messaging.Service](m, serviceName(name))
}

// MustGet panics if the service is unavailable.
func MustGet(m *wego.Mesa, name ...string) *messaging.Service {
	return wego.MustGetComponentAs[*messaging.Service](m, serviceName(name))
}

func serviceName(name []string) string {
	if len(name) > 0 {
		return name[0]
	}
	return "messaging"
}
