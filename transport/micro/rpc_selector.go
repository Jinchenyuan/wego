package micro

import (
	"sync"

	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/selector"
)

// In v5.19.1 the registry cache finishes singleflight before publishing
// the result. A second cold lookup can hit its rate limit and see no nodes.
// Gate the first Select and rearm after a service disappears. Each caller gets its own
// strategy, filters and iterator, and no RPC or lookup is retried.
type rpcSelector struct {
	selector.Selector
	ready sync.Map // service name -> *sync.Once
}

func (s *rpcSelector) Init(opts ...selector.Option) error {
	if err := s.Selector.Init(opts...); err != nil {
		return err
	}
	s.ready.Clear()
	return nil
}

func (s *rpcSelector) Select(service string, opts ...selector.SelectOption) (selector.Next, error) {
	gate, ok := s.ready.Load(service)
	if !ok {
		gate, _ = s.ready.LoadOrStore(service, new(sync.Once))
	}
	var next selector.Next
	var err error
	gate.(*sync.Once).Do(func() {
		next, err = s.Selector.Select(service, opts...)
	})
	if next == nil && err == nil {
		next, err = s.Selector.Select(service, opts...)
	}
	if err != nil {
		s.ready.CompareAndDelete(service, gate)
	}
	return next, err
}

// go-micro v5.19.1 calls Select synchronously before it starts the
// request timer, then invokes Next inside its timed call worker. Defer
// the lookup to that worker. Each call still gets one iterator, including
// when retries are enabled. No extra goroutine is needed on cache hits.
type callSelector struct{ selector.Selector }

func (s *callSelector) Select(service string, opts ...selector.SelectOption) (selector.Next, error) {
	var next selector.Next
	var err error
	return func() (*registry.Node, error) {
		if next == nil && err == nil {
			next, err = s.Selector.Select(service, opts...)
		}
		if err != nil {
			return nil, err
		}
		return next()
	}, nil
}
