// Package ownership connects built-in backends to the runtime without
// extending the public Stream contract or importing drivers into messaging.
package ownership

import (
	"context"
	"reflect"
	"sync"
)

// Publish borrows Data only until return. Headers are borrowed too unless
// privateHeaders indicates the runtime already detached them for middleware.
// M is messaging.Message, parameterized to avoid a package import cycle.
type Publish[M any] func(ctx context.Context, topic string, msg M, privateHeaders bool) (string, error)

// Only built-ins register during package initialization. Exact types matter:
// a decorator embedding a driver may override Publish or retain its arguments.
var publishers sync.Map

func Register[S, M any](publish func(S, context.Context, string, M, bool) (string, error)) {
	publishers.Store(reflect.TypeFor[S](), func(stream any) Publish[M] {
		s := stream.(S)
		return func(ctx context.Context, topic string, msg M, privateHeaders bool) (string, error) {
			return publish(s, ctx, topic, msg, privateHeaders)
		}
	})
}

// Bind resolves the adapter once, when constructing a service.
func Bind[M any](stream any) Publish[M] {
	factory, ok := publishers.Load(reflect.TypeOf(stream))
	if !ok {
		return nil
	}
	return factory.(func(any) Publish[M])(stream)
}
