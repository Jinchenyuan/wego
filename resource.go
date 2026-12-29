package wego

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Jinchenyuan/wego/telemetry"
)

// Resource is owned by one Mesa. Check and Close are optional. Check must
// honor its context and tolerate concurrent shutdown. Mesa also runs Close
// if Open returns a partially initialized handle and an error.
type Resource struct {
	Value any
	Check func(context.Context) error
	Close func() error
}

// ResourceFactory describes a named resource. Validate runs before Mesa opens resources.
type ResourceFactory struct {
	Name     string
	Disabled bool
	Validate func() error
	Open     func(*telemetry.Runtime, *telemetry.Registry) (Resource, error)
}

// WithResource installs the last configuration for a name. Disabled removes
// an earlier configuration. Resources open in order and close in reverse.
func WithResource(f ResourceFactory) Options {
	f.Name = strings.TrimSpace(f.Name)
	return func(o *options) {
		for i, old := range o.resources {
			if old.Name == f.Name {
				if f.Disabled {
					o.resources = slices.Delete(o.resources, i, i+1)
				} else {
					o.resources[i] = f
				}
				return
			}
		}
		if !f.Disabled {
			o.resources = append(o.resources, f)
		}
	}
}

// GetResourceAs borrows a handle. It returns false if the name or type does
// not match, or if Mesa has detached its resources at shutdown.
func GetResourceAs[T any](m *Mesa, name string) (T, bool) {
	if m == nil {
		var zero T
		return zero, false
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	v, ok := m.handles[strings.TrimSpace(name)].Value.(T)
	return v, ok
}

// MustGetResourceAs panics if the named handle is unavailable.
func MustGetResourceAs[T any](m *Mesa, name string) T {
	value, ok := GetResourceAs[T](m, name)
	if !ok {
		panic(fmt.Sprintf("resource %q not found or has unexpected type", name))
	}
	return value
}

func (o *options) validateExtensions() error {
	var result error
	for _, f := range o.resources {
		if f.Name == "" || f.Name == "etcd" || f.Name == "rpc" || strings.HasPrefix(f.Name, "rpc.") || strings.HasPrefix(f.Name, "component.") {
			result = errors.Join(result, &ConfigError{"resources.name", "empty or reserved health check name"})
		}
		if f.Open == nil {
			result = errors.Join(result, &ConfigError{"resources." + f.Name, "missing Open function"})
		}
		if f.Validate != nil {
			result = errors.Join(result, f.Validate())
		}
	}
	for _, f := range o.factories {
		if f.New == nil {
			result = errors.Join(result, &ConfigError{"components", "missing factory function"})
		}
		if f.Validate != nil {
			result = errors.Join(result, f.Validate(o.hasResource))
		}
	}
	return result
}

func (o *options) hasResource(name string) bool {
	name = strings.TrimSpace(name)
	for _, f := range o.resources {
		if f.Name == name {
			return true
		}
	}
	return false
}
