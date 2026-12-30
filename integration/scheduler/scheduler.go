// Package scheduler registers standalone Scheduler services with Mesa.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Jinchenyuan/wego"
	sched "github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/observe"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
)

// Backend separates static validation from binding to live Mesa resources.
// Validate returns a store for option checks only. It must perform no I/O.
// Open runs once per component after resources open. Register any cleanup
// for newly owned resources with Mesa.OnCleanup.
type Backend struct {
	Validate func(hasResource func(string) bool) (sched.Store, error)
	Open     func(*wego.Mesa) (sched.Store, error)
}

// Memory creates an independent store owned by each registered component.
func Memory(opts ...memory.Option) Backend {
	opts = slices.Clone(opts)
	return Backend{
		Validate: func(func(string) bool) (sched.Store, error) { return memory.New(opts...) },
		Open: func(m *wego.Mesa) (sched.Store, error) {
			store, err := memory.New(opts...)
			if err != nil {
				return nil, err
			}
			closeStore := func() error { return store.Close(context.Background()) }
			if err := m.OnCleanup(closeStore); err != nil {
				return nil, errors.Join(err, closeStore())
			}
			return store, nil
		},
	}
}

// FromStore borrows a store. Its owner closes it after all users stop.
func FromStore(store sched.Store) Backend {
	return Backend{
		Validate: func(func(string) bool) (sched.Store, error) { return store, nil },
		Open:     func(*wego.Mesa) (sched.Store, error) { return store, nil },
	}
}

// Config registers one service. Backend and ProducerOnly always take
// precedence over native options. Name and Namespace override them when set.
type Config struct {
	Name         string
	Namespace    string
	Backend      Backend
	ProducerOnly bool
	Options      []sched.Option
	Handlers     map[string]sched.Handler
	Metrics      bool // Register a local collector on Mesa's metrics endpoint.
	Tracing      bool // Trace schedules and link each execution to its producer.
	Baggage      bool // Persist and extract W3C baggage. Requires Tracing.
}

// WithConfig snapshots the options and handler map. Handler instances and
// borrowed stores remain shared. Additional handlers can register before Run.
func WithConfig(cfg Config) wego.Options {
	cfg.Options = slices.Clone(cfg.Options)
	cfg.Handlers = maps.Clone(cfg.Handlers)
	return wego.WithComponentFactory(wego.ComponentFactory{
		Validate: cfg.validate,
		New: func(m *wego.Mesa) (wego.Component, error) {
			store, err := cfg.Backend.Open(m)
			if err != nil {
				return nil, err
			}
			return cfg.build(m, store)
		},
	})
}

func (cfg Config) validate(has func(string) bool) error {
	if cfg.Backend.Validate == nil || cfg.Backend.Open == nil {
		return errors.Join(&wego.ConfigError{Field: "components.scheduler.backend", Message: "is required"}, sched.ErrStoreRequired)
	}
	store, err := cfg.Backend.Validate(has)
	if err != nil {
		return errors.Join(&wego.ConfigError{Field: "components.scheduler.backend", Message: "invalid backend or missing resource"}, err)
	}
	if _, err := cfg.build(nil, store); err != nil {
		return errors.Join(&wego.ConfigError{Field: "components.scheduler", Message: "invalid options or handlers"}, err)
	}
	return nil
}

// Use native validation for both preflight and live assembly. Neither
// construction nor handler registration calls into the store.
func (cfg Config) build(m *wego.Mesa, store sched.Store) (*sched.Service, error) {
	if cfg.Baggage && !cfg.Tracing {
		return nil, fmt.Errorf("%w: baggage requires tracing", sched.ErrInvalidOption)
	}
	opts := make([]sched.Option, 0, len(cfg.Options)+7)
	if cfg.Tracing && m != nil {
		tracing := observe.Tracing(m.Telemetry.TracerProvider(), observe.WithBaggage(cfg.Baggage))
		opts = append(opts, sched.WithScheduleMiddleware(tracing), sched.WithExecuteMiddleware(tracing))
	}
	opts = append(opts, cfg.Options...)
	opts = append(opts, sched.WithStore(store), sched.WithProducerOnly(cfg.ProducerOnly))
	if cfg.Name != "" {
		opts = append(opts, sched.WithName(cfg.Name))
	}
	if cfg.Namespace != "" {
		opts = append(opts, sched.WithNamespace(cfg.Namespace))
	}
	var registry *observe.Registry
	if cfg.Metrics {
		registry = observe.NewRegistry()
		opts = append(opts, sched.WithAdditionalObserver(registry))
	}
	s, err := sched.New(opts...)
	if err != nil {
		return nil, err
	}
	for _, typ := range slices.Sorted(maps.Keys(cfg.Handlers)) {
		if err := s.Handle(typ, cfg.Handlers[typ]); err != nil {
			return nil, fmt.Errorf("handler %q: %w", typ, err)
		}
	}
	if registry != nil && m != nil {
		m.Metrics.RegisterCollector(registry)
	}
	return s, nil
}

func serviceName(name []string) string {
	if len(name) > 0 {
		return name[0]
	}
	return "scheduler"
}

// Get borrows the default service or the named service.
func Get(m *wego.Mesa, name ...string) (*sched.Service, bool) {
	return wego.GetComponentAs[*sched.Service](m, serviceName(name))
}

// MustGet panics when the requested service is unavailable.
func MustGet(m *wego.Mesa, name ...string) *sched.Service {
	return wego.MustGetComponentAs[*sched.Service](m, serviceName(name))
}
