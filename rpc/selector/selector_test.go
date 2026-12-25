package selector_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func nodes(service string) []discovery.Instance {
	return []discovery.Instance{
		{Service: service, ID: "a", Address: "localhost:1", Weight: 3},
		{Service: service, ID: "b", Address: "localhost:2"},
		{Service: service, ID: "c", Address: "localhost:3", Weight: 2},
	}
}

func TestSelectorInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, s := range []selector.Selector{selector.RoundRobin(), selector.Random(), selector.WeightedRoundRobin(), selector.LeastInFlight(), selector.P2C(), selector.Adaptive(), selector.ByID(), selector.ConsistentHash()} {
		if _, err := s.Select(t.Context(), nil); !errors.Is(err, discovery.ErrNoInstances) {
			t.Fatal(err)
		}
		if _, err := s.Select(ctx, nodes("svc")); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
}

func TestSelectorRotations(t *testing.T) {
	ctx := t.Context()
	assignments := func(s selector.Selector, ns []discovery.Instance, count int) string {
		t.Helper()
		var order string
		for range count {
			n, err := s.Select(ctx, ns)
			if err != nil || !slices.Contains(ns, n) {
				t.Fatal(n, err)
			}
			order += n.ID
		}
		return order
	}
	a, b := nodes("one"), nodes("two")
	for _, s := range []selector.Selector{selector.RoundRobin(), selector.LeastInFlight()} {
		if assignments(s, a, 4) != "abca" || assignments(s, b, 2) != "ab" || assignments(s, a, 2) != "bc" {
			t.Fatal("rotation leaked between services")
		}
	}
	weighted := selector.WeightedRoundRobin()
	if got := assignments(weighted, a, 6); got != "acabca" {
		t.Fatal(got)
	}
	a[0].Weight = 1
	a[2].Weight = 0
	if got := assignments(weighted, a, 6); got != "abcabc" {
		t.Fatal(got)
	}
	if got := assignments(weighted, a[1:], 4); got != "bcbc" {
		t.Fatal(got)
	}
	assignments(selector.Random(), a, 100)
}

func TestSelectorConcurrent(t *testing.T) {
	ns := nodes("svc")
	s := selector.WeightedRoundRobin()
	var calls [3]atomic.Int64
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			for range 100 {
				n, err := s.Select(t.Context(), ns)
				if err != nil {
					t.Error(err)
					return
				}
				calls[slices.Index(ns, n)].Add(1)
			}
		})
	}
	wg.Wait()
	for i, want := range []int64{600, 200, 400} {
		if got := calls[i].Load(); got != want {
			t.Fatalf("node %d got %d calls, want %d", i, got, want)
		}
	}
}

func TestSelectorAffinity(t *testing.T) {
	ns := nodes("svc")
	mixed := slices.Clone(ns)
	slices.Reverse(mixed)
	mixed[0].Address = "localhost:42"
	a, b := selector.ConsistentHash(), selector.ConsistentHash()
	if _, err := a.Select(t.Context(), ns); err != selector.ErrMissingHashKey {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for i := range 1024 {
		ctx := selector.WithHashKey(t.Context(), strconv.Itoa(i))
		n, err := a.Select(ctx, ns)
		if err != nil {
			t.Fatal(err)
		}
		seen[n.ID]++
		if got, err := b.Select(ctx, mixed); err != nil || got.ID != n.ID {
			t.Fatal("unstable assignment", got, n, err)
		}
		if got, err := a.Select(ctx, ns[1:]); err != nil || got.ID == "a" || n.ID != "a" && got.ID != n.ID {
			t.Fatal("unrelated key remapped", got, n, err)
		}
	}
	if len(seen) != 3 {
		t.Fatal(seen)
	}
}

func TestSelectorTarget(t *testing.T) {
	ns := nodes("svc")
	s := selector.ByID()
	if _, err := s.Select(t.Context(), ns); err != selector.ErrMissingTarget {
		t.Fatal(err)
	}
	if _, err := s.Select(selector.WithTarget(t.Context(), "other"), ns); err != discovery.ErrUnavailable {
		t.Fatal(err)
	}
	if got, err := s.Select(selector.WithTarget(t.Context(), "c"), ns); err != nil || got != ns[2] {
		t.Fatal(got, err)
	}
}
