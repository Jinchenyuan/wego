package wego

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Jinchenyuan/wego/rpc"
)

type Component interface {
	Start(context.Context) error
	Name() string
}

// ReadyComponent opts a component into Mesa readiness. CheckReady must be
// concurrency-safe and return only errors suitable for a public health page.
type ReadyComponent interface {
	Component
	CheckReady(context.Context) error
}

var ErrComponentNotFound = errors.New("component not found")
var ErrComponentExists = errors.New("component already registered")

func normalizeComponentName(name string) string {
	return strings.TrimSpace(name)
}

func GetComponentAs[T any](m *Mesa, name string) (T, bool) {
	var zero T
	if m == nil {
		return zero, false
	}

	component, ok := m.GetComponent(name)
	if !ok {
		return zero, false
	}

	typed, ok := component.(T)
	if !ok {
		return zero, false
	}

	return typed, true
}

func MustGetComponentAs[T any](m *Mesa, name string) T {
	component, ok := GetComponentAs[T](m, name)
	if ok {
		return component
	}

	panic(fmt.Sprintf("component %q not found or has unexpected type", name))
}

// RegisterComponent adds the entire batch in order or leaves the registry unchanged.
func (m *Mesa) RegisterComponent(items ...Component) error {
	if state := m.State(); state != "" && state != StateNew {
		return ErrRuntimeStarted
	}
	// Name may consult Mesa. Resolve names without holding the lifecycle lock,
	// then recheck the registration boundary before publishing the batch.
	names := make([]string, len(items))
	seen := make(map[string]struct{}, len(items))
	for i, c := range items {
		if rpc.IsNil(c) {
			return errors.New("component is nil")
		}
		name := normalizeComponentName(c.Name())
		if name == "" {
			return errors.New("component name is empty")
		}
		if _, duplicate := seen[name]; duplicate {
			return fmt.Errorf("%w: %s", ErrComponentExists, name)
		}
		seen[name] = struct{}{}
		names[i] = name
	}
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	if m.state != "" && m.state != StateNew {
		return ErrRuntimeStarted
	}
	for _, name := range names {
		if _, ok := m.componentIndex[name]; ok {
			return fmt.Errorf("%w: %s", ErrComponentExists, name)
		}
	}
	m.components = append(m.components, items...)
	for i, name := range names {
		m.componentIndex[name] = items[i]
	}
	return nil
}

func (m *Mesa) GetComponent(name string) (Component, bool) {
	if m == nil {
		return nil, false
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	c, ok := m.componentIndex[normalizeComponentName(name)]
	return c, ok
}

func (m *Mesa) MustGetComponent(name string) Component {
	c, ok := m.GetComponent(name)
	if !ok {
		panic(fmt.Sprintf("%v: %s", ErrComponentNotFound, name))
	}
	return c
}

func (m *Mesa) Components() []Component {
	if m == nil {
		return nil
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	return append([]Component(nil), m.components...)
}

// ComponentFactory validates dependencies against the final resource set.
// New builds a component after all resources are open. Mesa registers it
// using Component.Name and starts it only when Run is called.
type ComponentFactory struct {
	Validate func(hasResource func(string) bool) error
	New      func(*Mesa) (Component, error)
}

// WithComponentFactory queues a factory in registration order.
func WithComponentFactory(f ComponentFactory) Options {
	return func(o *options) { o.factories = append(o.factories, f) }
}

func (m *Mesa) buildComponents() error {
	for i, f := range m.opts.factories {
		c, err := f.New(m)
		if err != nil {
			return fmt.Errorf("build component %d: %w", i, err)
		}
		if err = m.RegisterComponent(c); err != nil {
			return err
		}
	}
	return nil
}
