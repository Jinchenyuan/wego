package micro

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/selector"
)

type coldSelector struct {
	selector.Selector
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (c *coldSelector) Select(service string, opts ...selector.SelectOption) (selector.Next, error) {
	if service == "missing" {
		return nil, selector.ErrNotFound
	}
	if service == "orders" {
		if c.calls.Add(1) == 1 {
			close(c.entered)
			<-c.release
		} else {
			select {
			case <-c.release:
			default:
				return nil, selector.ErrNotFound
			}
		}
	}
	var options selector.SelectOptions
	for _, opt := range opts {
		opt(&options)
	}
	return options.Strategy(nil), nil
}

func TestRPCSelectorColdStart(t *testing.T) {
	base := &coldSelector{entered: make(chan struct{}), release: make(chan struct{})}
	s := &rpcSelector{Selector: base}
	lookup := func(service, id string) {
		next, err := s.Select(service, selector.WithStrategy(func([]*registry.Service) selector.Next {
			return func() (*registry.Node, error) { return &registry.Node{Id: id}, nil }
		}))
		if err != nil {
			t.Error(err)
			return
		}
		if node, err := next(); err != nil || node.Id != id {
			t.Errorf("unexpected node for %s: %v, %v", id, node, err)
		}
	}

	var wg, started sync.WaitGroup
	wg.Go(func() { lookup("orders", "first") })
	<-base.entered
	started.Add(63)
	for i := range 63 {
		wg.Go(func() {
			started.Done()
			lookup("orders", strconv.Itoa(i))
		})
	}
	started.Wait()
	lookup("other", "independent")
	close(base.release)
	wg.Wait()
	if got := base.calls.Load(); got != 64 {
		t.Errorf("got %d selections, want one per caller", got)
	}
	if _, err := s.Select("missing"); !errors.Is(err, selector.ErrNotFound) {
		t.Fatalf("missing service: %v", err)
	}
	if _, ok := s.ready.Load("missing"); ok {
		t.Error("failed lookup retained a gate")
	}
}

type changingSelector struct {
	selector.Selector
	node string
}

func (s *changingSelector) Init(...selector.Option) error { return nil }

func (s *changingSelector) Select(string, ...selector.SelectOption) (selector.Next, error) {
	id := s.node
	if id == "" {
		return nil, selector.ErrNotFound
	}
	return func() (*registry.Node, error) { return &registry.Node{Id: id}, nil }, nil
}

func TestRPCSelectorRecovery(t *testing.T) {
	base := &changingSelector{}
	s := &rpcSelector{Selector: base}
	for _, id := range []string{"", "first", "", "second"} {
		base.node = id
		next, err := s.Select("orders")
		if id == "" {
			if !errors.Is(err, selector.ErrNotFound) {
				t.Fatalf("missing service: %v", err)
			}
			if _, ready := s.ready.Load("orders"); ready {
				t.Error("missing service still marked ready")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if node, err := next(); err != nil || node.Id != id {
			t.Fatalf("wanted %q, got %v, %v", id, node, err)
		}
	}
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	if _, ready := s.ready.Load("orders"); ready {
		t.Fatal("reinitialized selector retained its previous state")
	}
}
