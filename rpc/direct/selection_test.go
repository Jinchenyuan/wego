package direct

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

// Exercise selection and reservation directly so no socket I/O or wall
// clock delays can interfere with the health and concurrency assertions.
func selectorClient(t *testing.T, policy selector.Selector) (*ServiceClient, *serviceState) {
	t.Helper()
	var r discovery.Memory
	for _, id := range []string{"a", "b", "c"} {
		_, err := r.Register(t.Context(), discovery.Instance{Service: "svc", ID: id, Address: "localhost:1234"})
		must(t, err)
	}
	c := serviceClient(t, &r, WithSelector(policy))
	state, err := c.lookup(t.Context(), "svc")
	must(t, err)
	return c, state
}

func TestSelectorReservation(t *testing.T) {
	c, s := selectorClient(t, selector.LeastInFlight())
	pick := func(id string) reservation {
		t.Helper()
		n, err := c.pick(t.Context(), "m", s)
		must(t, err)
		if n.Instance().ID != id {
			t.Fatalf("got %s, want %s", n.Instance().ID, id)
		}
		return n
	}
	first, second, third := pick("a"), pick("b"), pick("c")
	c.release(s, second, routing.Reached)
	c.release(s, pick("b"), routing.Reached)
	c.release(s, pick("b"), routing.Reached)
	c.release(s, first, routing.Reached)
	c.release(s, third, routing.Reached)
	c.release(s, pick("c"), routing.Reached)
}

func TestSelectorCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var candidates string
		c, s := selectorClient(t, selector.Func(func(ctx context.Context, ns []discovery.Instance) (discovery.Instance, error) {
			candidates = ""
			for _, n := range ns {
				candidates += n.ID
			}
			return ns[len(ns)-1], nil
		}))
		for _, want := range []string{"abc", "ab", "a"} {
			n, err := c.pick(t.Context(), "m", s)
			must(t, err)
			if candidates != want {
				t.Fatal(candidates, want)
			}
			c.release(s, n, routing.Failed)
		}
		if _, err := c.pick(t.Context(), "m", s); err != discovery.ErrUnavailable {
			t.Fatal(err)
		}
		time.Sleep(101 * time.Millisecond)
		n, err := c.pick(t.Context(), "m", s)
		must(t, err)
		if candidates != "abc" {
			t.Fatal(candidates)
		}
		c.release(s, n, routing.Reached)
	})
}

func TestSelectorCustom(t *testing.T) {
	ctx := t.Context()
	for _, policy := range []selector.Selector{nil, selector.Func(nil)} {
		if _, err := NewServiceClient(&discovery.Memory{}, WithSelector(policy)); err != rpc.ErrInvalidClient {
			t.Fatal(err)
		}
	}
	var c *ServiceClient
	var s *serviceState
	denied := errors.New("route denied")
	var count int
	c, s = selectorClient(t, selector.Func(func(ctx context.Context, ns []discovery.Instance) (discovery.Instance, error) {
		count++
		// The callback runs outside the client lock and owns its input.
		snapshot, err := c.Instances(ctx, "svc")
		must(t, err)
		if !slices.Equal(snapshot, ns) {
			t.Fatal(snapshot, ns)
		}
		switch selector.Method(ctx) {
		case "reject":
			return discovery.Instance{}, denied
		case "forged":
			ns[0].Address = "localhost:4321"
		case "sort":
			slices.Reverse(ns)
		case "inspect":
			if selector.InFlight(ctx, "c") != 1 || selector.InFlight(ctx, "a") != 0 {
				t.Fatal("wrong in-flight counts")
			}
		default:
			t.Fatal("method missing")
		}
		return ns[0], nil
	}))
	if err := c.Call(ctx, "svc", "reject", 0, new(int)); err != denied {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "svc", "forged", 0, new(int)); err != selector.ErrInvalidSelection {
		t.Fatal(err)
	}
	if count != 2 || len(c.pools) != 0 {
		t.Fatal("unexpected fallback or connection")
	}
	n, err := c.pick(ctx, "sort", s)
	must(t, err)
	if n.Instance().ID != "c" {
		t.Fatal(n.Instance())
	}
	m, err := c.pick(ctx, "inspect", s)
	must(t, err)
	c.release(s, m, routing.Reached)
	c.release(s, n, routing.Reached)
}

func TestSelectorRetiredDuringSelection(t *testing.T) {
	ctx := t.Context()
	entered, resume := make(chan struct{}), make(chan struct{})
	c, s := selectorClient(t, selector.Func(func(ctx context.Context, ns []discovery.Instance) (discovery.Instance, error) {
		close(entered)
		select {
		case <-resume:
		case <-ctx.Done():
		}
		return ns[0], nil
	}))
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "svc", "m", 0, new(int)) }()
	waitFor(t, entered)
	// Even a new registration with identical values is a different owner.
	ns, err := c.Instances(ctx, "svc")
	must(t, err)
	c.update("svc", s, ns[1:])
	c.update("svc", s, ns)
	close(resume)
	if err := waitFor(t, done); err != discovery.ErrUnavailable {
		t.Fatal(err)
	}
	if len(c.pools) != 0 {
		t.Fatal("stale selection opened a pool")
	}
}

func TestSelectorCancellation(t *testing.T) {
	entered := make(chan struct{}, 2)
	c, _ := selectorClient(t, selector.Func(func(ctx context.Context, ns []discovery.Instance) (discovery.Instance, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return ns[0], nil
	}))
	ctx := t.Context()
	if err := c.Call(ctx, "svc", "m", 0, new(int), rpc.WithTimeout(20*time.Millisecond)); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	waitFor(t, entered)
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "svc", "m", 0, new(int)) }()
	waitFor(t, entered)
	must(t, c.Close())
	if err := waitFor(t, done); err != ErrClosed {
		t.Fatal(err)
	}
}

func TestSelectorReentrantClose(t *testing.T) {
	var c *ServiceClient
	c, _ = selectorClient(t, selector.Func(func(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
		if _, err := c.HealthSnapshot(ctx, "svc", "m"); err != nil {
			return discovery.Instance{}, err
		}
		return nodes[0], c.Close()
	}))
	done := make(chan error, 1)
	go func() { done <- c.Call(t.Context(), "svc", "m", 0, new(int)) }()
	if err := waitFor(t, done); err != ErrClosed {
		t.Fatalf("selection completed after client close: %v", err)
	}
	if len(c.pools) != 0 {
		t.Fatal("selection opened a pool after close")
	}
}

func TestSelectorWeightChangeReusesPool(t *testing.T) {
	c, s := selectorClient(t, selector.WeightedRoundRobin())
	n, err := c.pick(t.Context(), "m", s)
	must(t, err)
	c.release(s, n, routing.Reached)
	ns, err := c.Instances(t.Context(), "svc")
	must(t, err)
	ns[0].Weight = 7
	c.update("svc", s, ns)
	next, err := c.pick(t.Context(), "m", s)
	must(t, err)
	if n.pool != next.pool || next.Instance().Weight != 7 {
		t.Fatal("pool lost after weight update")
	}
	c.release(s, next, routing.Reached)
}

func TestSelectorPoolFollowsGeneration(t *testing.T) {
	c, s := selectorClient(t, selector.ByID())
	pick := func(id string) reservation {
		t.Helper()
		r, err := c.pick(selector.WithTarget(t.Context(), id), "m", s)
		must(t, err)
		return r
	}
	a, b := pick("a"), pick("b")
	// Remove the first ID. The old pool must drain while b moves to slot 0.
	nodes, err := c.Instances(t.Context(), "svc")
	must(t, err)
	c.update("svc", s, nodes[1:])
	moved := pick("b")
	if moved.pool != b.pool || moved.Target != b.Target {
		t.Fatal("membership reordering lost the surviving pool")
	}
	c.release(s, moved, routing.Reached)
	c.update("svc", s, nodes)
	fresh := pick("a")
	if fresh.pool == a.pool || fresh.pool == b.pool {
		t.Fatal("new generation reused a previous pool")
	}
	c.release(s, a, routing.Failed)
	c.release(s, b, routing.Reached)
	c.release(s, fresh, routing.Reached)
	again := pick("a")
	if again.pool != fresh.pool || len(c.pools) != 2 {
		t.Fatal("late feedback changed current pool ownership")
	}
	c.release(s, again, routing.Reached)
}

// BenchmarkSelector measures selection and release with a warm snapshot.
// It excludes discovery, network I/O and request encoding.
func BenchmarkSelector(b *testing.B) {
	benchmarkSelectors(b)
}

func BenchmarkOutlierSelector(b *testing.B) { benchmarkSelectors(b, WithOutlierDetection()) }

func benchmarkSelectors(b *testing.B, opts ...Option) {
	for _, tc := range []struct {
		name   string
		policy selector.Selector
	}{
		{"RoundRobin", selector.RoundRobin()},
		{"Random", selector.Random()},
		{"WeightedRoundRobin", selector.WeightedRoundRobin()},
		{"LeastInFlight", selector.LeastInFlight()},
		{"P2C", selector.P2C()},
		{"Adaptive", selector.Adaptive()},
		{"ConsistentHash", selector.ConsistentHash()},
		{"ByID", selector.ByID()},
		{"Custom", selector.Func(func(_ context.Context, ns []discovery.Instance) (discovery.Instance, error) { return ns[0], nil })},
	} {
		b.Run(tc.name, func(b *testing.B) {
			c, err := NewServiceClient(&discovery.Memory{}, append(opts, WithSelector(tc.policy))...)
			must(b, err)
			defer c.Close()
			ctx := selector.WithTarget(selector.WithHashKey(b.Context(), "room-42"), "c")
			s := c.newService()
			var items []discovery.Instance
			for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
				items = append(items, discovery.Instance{ID: id, Service: "svc", Address: "localhost:1234"})
			}
			c.update("svc", s, items)
			b.ReportAllocs()
			for b.Loop() {
				n, err := c.pick(ctx, "m", s)
				if err != nil {
					b.Fatal(err)
				}
				n.RTT = time.Millisecond
				c.release(s, n, routing.Reached)
			}
		})
	}
}
