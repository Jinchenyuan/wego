package direct

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

type watchFunc func(context.Context, string, func([]discovery.Instance)) error

func (f watchFunc) Watch(ctx context.Context, name string, publish func([]discovery.Instance)) error {
	return f(ctx, name, publish)
}

func serviceClient(t *testing.T, r discovery.Resolver, opts ...Option) *ServiceClient {
	t.Helper()
	c, err := NewServiceClient(r, opts...)
	must(t, err)
	t.Cleanup(func() { must(t, c.Close()) })
	return c
}

func TestDiscoverySharedWatchAndBudget(t *testing.T) {
	var attempts atomic.Int32
	entered := make(chan struct{}, 1)
	c := serviceClient(t, watchFunc(func(ctx context.Context, _ string, _ func([]discovery.Instance)) error {
		attempts.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}))
	ctx := t.Context()
	var options int
	err := c.Call(ctx, "svc", "echo", 1, new(int), func(o *rpc.CallOptions) { options++; o.Timeout = 20 * time.Millisecond })
	if !errors.Is(err, context.DeadlineExceeded) || options != 1 {
		t.Fatal(err, options)
	}
	waitFor(t, entered)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			_, err := c.Instances(ctx, "svc")
			if !errors.Is(err, ErrClosed) {
				t.Error(err)
			}
		})
	}
	must(t, c.Close())
	wg.Wait()
	if attempts.Load() != 1 {
		t.Fatal(attempts.Load())
	}
}

func TestDiscoveryRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		lost := errors.New("registry unreachable")
		drop, recoverWatch := make(chan struct{}), make(chan struct{})
		node := discovery.Instance{Service: "svc", ID: "a", Address: "localhost:123"}
		var attempts atomic.Int32
		c := serviceClient(t, watchFunc(func(ctx context.Context, _ string, publish func([]discovery.Instance)) error {
			switch attempts.Add(1) {
			case 1:
				return lost
			case 2:
				publish([]discovery.Instance{node})
				select {
				case <-drop:
					return lost
				case <-ctx.Done():
					return ctx.Err()
				}
			default:
				select {
				case <-recoverWatch:
				case <-ctx.Done():
					return ctx.Err()
				}
				publish(nil)
				<-ctx.Done()
				return ctx.Err()
			}
		}), WithStaleTimeout(100*time.Millisecond))
		if _, err := c.Instances(ctx, "svc"); !errors.Is(err, discovery.ErrUnavailable) || !errors.Is(err, lost) {
			t.Fatal(err)
		}
		eventually(t, func() bool { ns, err := c.Instances(ctx, "svc"); return err == nil && len(ns) == 1 })
		close(drop)
		eventually(t, func() bool { return attempts.Load() >= 3 })
		ns, err := c.Instances(ctx, "svc")
		must(t, err)
		if len(ns) != 1 || ns[0] != node {
			t.Fatal(ns)
		}
		eventually(t, func() bool { _, err := c.Instances(ctx, "svc"); return errors.Is(err, lost) })
		close(recoverWatch)
		eventually(t, func() bool { ns, err := c.Instances(ctx, "svc"); return err == nil && len(ns) == 0 })
		if err := c.Call(ctx, "svc", "echo", 1, new(int)); !errors.Is(err, discovery.ErrNoInstances) {
			t.Fatal(err)
		}
	})
}

func TestDiscoveryAddressChangeDrainsCalls(t *testing.T) {
	ctx := t.Context()
	started, finish := make(chan struct{}), make(chan struct{})
	first := NewMuxServer()
	must(t, Register(first, "svc", "echo", codec.JSON, func(ctx context.Context, x *int) (*int, error) {
		close(started)
		select {
		case <-finish:
			return x, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}))
	must(t, first.Start(ctx, loopback))
	defer first.Stop(ctx)
	second := NewMuxServer()
	must(t, Register(second, "svc", "echo", codec.JSON, echo[int]))
	must(t, second.Start(ctx, loopback))
	defer second.Stop(ctx)
	var r discovery.Memory
	node := discovery.Instance{Service: "svc", ID: "a", Address: first.Addr().String()}
	old, err := r.Register(ctx, node)
	must(t, err)
	c := serviceClient(t, &r)
	result := make(chan error, 1)
	var slow int
	go func() { result <- c.Call(ctx, "svc", "echo", 1, &slow) }()
	waitFor(t, started)
	must(t, old.Close(ctx))
	node.Address = second.Addr().String()
	replacement, err := r.Register(ctx, node)
	must(t, err)
	defer replacement.Close(ctx)
	eventually(t, func() bool { ns, err := c.Instances(ctx, "svc"); return err == nil && len(ns) == 1 && ns[0] == node })
	var fast int
	must(t, c.Call(ctx, "svc", "echo", 2, &fast))
	close(finish)
	must(t, waitFor(t, result))
	if fast != 2 || slow != 1 {
		t.Fatal(fast, slow)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pools) != 1 {
		t.Fatal("retired pool leaked")
	}
}

func TestDiscoveryFailedNodeNoReplay(t *testing.T) {
	ctx := t.Context()
	var r discovery.Memory
	s := registeredServer(t, &r, "b", "svc")
	must(t, s.Start(ctx, loopback))
	defer s.Stop(ctx)
	l, err := net.Listen("tcp", loopback)
	must(t, err)
	addr := l.Addr().String()
	must(t, l.Close())
	h, err := r.Register(ctx, discovery.Instance{Service: "svc", ID: "a", Address: addr})
	must(t, err)
	defer h.Close(ctx)
	c := serviceClient(t, &r)
	var got int
	var network net.Error
	if err := c.Call(ctx, "svc", "echo", 1, &got); !errors.As(err, &network) || got != 0 {
		t.Fatal("unexpected fallback", got, err)
	}
	for i := range 3 {
		must(t, c.Call(ctx, "svc", "echo", i, &got))
		if got != i {
			t.Fatal(got)
		}
	}
}

type brokenJSON struct{}

func (brokenJSON) MarshalJSON() ([]byte, error) { return nil, io.EOF }

func TestDiscoveryCodecFailureKeepsNode(t *testing.T) {
	ctx := t.Context()
	var r discovery.Memory
	s := registeredServer(t, &r, "a", "svc")
	must(t, s.Start(ctx, loopback))
	defer s.Stop(ctx)
	c := serviceClient(t, &r)
	var got int
	if err := c.Call(ctx, "svc", "echo", brokenJSON{}, &got); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	must(t, c.Call(ctx, "svc", "echo", 1, &got))
	if got != 1 {
		t.Fatal(got)
	}
}
