package rpcexample

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/discovery/etcd"
	"github.com/Jinchenyuan/wego/rpc/selector"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type namedEcho struct {
	echoService
	name string
}

func (e namedEcho) Join(ctx context.Context, left, right string) (string, error) {
	if left == "node" {
		return e.name, nil
	}
	return e.echoService.Join(ctx, left, right)
}

func TestGeneratedDiscovery(t *testing.T) {
	exerciseDiscovery(t, &discovery.Memory{})
}

func TestEtcdGeneratedDiscovery(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	registry, err := etcd.New(cli)
	if err != nil {
		t.Fatal(err)
	}
	exerciseDiscovery(t, registry)
}

func exerciseDiscovery(t *testing.T, r interface {
	discovery.Registry
	discovery.Resolver
}) {
	t.Helper()
	ctx := t.Context()
	c, err := direct.NewServiceClient(r)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	echo, err := NewEchoRPC(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := echo.Ping(ctx); !errors.Is(err, discovery.ErrNoInstances) {
		t.Fatal(err)
	}
	start := func(id string) *direct.Server {
		t.Helper()
		var weight uint16
		if id == "a" {
			weight = 3
		}
		s := direct.NewMuxServer(direct.WithRegistry(r), direct.WithInstanceID(id), direct.WithWeight(weight))
		if err := RegisterEchoRPC(s, namedEcho{name: id}); err != nil {
			t.Fatal(err)
		}
		if err := s.Start(ctx, "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		return s
	}
	stop := func(s *direct.Server) {
		t.Helper()
		if err := s.Stop(ctx); err != nil {
			t.Error(err)
		}
	}
	await := func(count int) {
		t.Helper()
		until, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		for {
			ns, err := c.Instances(until, "echo")
			if err != nil {
				t.Fatal(err)
			}
			if len(ns) == count {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	b := start("b")
	defer stop(b)
	a := start("a")
	defer stop(a)
	await(2)
	t.Run("selectors", func(t *testing.T) { exerciseSelectors(t, r) })
	for _, want := range []string{"a", "b", "a", "b"} {
		if got, err := echo.Join(ctx, "node", ""); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	var counts [2]atomic.Int64
	var wg sync.WaitGroup
	const workers = 16
	const calls = 32
	for range workers {
		wg.Go(func() {
			for range calls {
				got, err := echo.Join(ctx, "node", "")
				if err != nil || (got != "a" && got != "b") {
					t.Errorf("node %q, error %v", got, err)
					return
				}
				counts[got[0]-'a'].Add(1)
			}
		})
	}
	wg.Wait()
	for i := range counts {
		if n := counts[i].Load(); n != workers*calls/2 {
			t.Fatalf("node %d received %d calls", i, n)
		}
	}
	stop(a)
	await(1)
	if got, err := echo.Join(ctx, "node", ""); err != nil || got != "b" {
		t.Fatal(got, err)
	}
	exercise(t, c)
	stop(b)
	await(0)
	if err := echo.Ping(ctx); !errors.Is(err, discovery.ErrNoInstances) {
		t.Fatal(err)
	}
	restarted := start("a")
	defer stop(restarted)
	await(1)
	if got, err := echo.Join(ctx, "node", ""); err != nil || got != "a" {
		t.Fatal(got, err)
	}
}

// Both the in-memory and etcd tests use the same generated Echo methods.
func exerciseSelectors(t *testing.T, r discovery.Resolver) {
	t.Helper()
	ctx := t.Context()
	proxy := func(policy selector.Selector) Echo {
		t.Helper()
		c, err := direct.NewServiceClient(r, direct.WithSelector(policy))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		e, err := NewEchoRPC(c)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	node := func(ctx context.Context, e Echo) string {
		t.Helper()
		n, err := e.Join(ctx, "node", "")
		if err != nil || (n != "a" && n != "b") {
			t.Fatal(n, err)
		}
		return n
	}
	weighted := proxy(selector.WeightedRoundRobin())
	counts := map[string]int{}
	for range 16 {
		counts[node(ctx, weighted)]++
	}
	if counts["a"] != 12 || counts["b"] != 4 {
		t.Fatal(counts)
	}
	target := proxy(selector.ByID())
	if got := node(selector.WithTarget(ctx, "b"), target); got != "b" {
		t.Fatal(got)
	}
	if err := target.Ping(selector.WithTarget(ctx, "unknown")); !errors.Is(err, discovery.ErrUnavailable) {
		t.Fatal(err)
	}
	if err := target.Ping(ctx); !errors.Is(err, selector.ErrMissingTarget) {
		t.Fatal(err)
	}
	hash := proxy(selector.ConsistentHash())
	key := selector.WithHashKey(ctx, "room-42")
	want := node(key, hash)
	for range 5 {
		if got := node(key, hash); got != want {
			t.Fatal(got, want)
		}
	}
	node(ctx, proxy(selector.Random()))
	custom := proxy(selector.Func(func(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
		if selector.Method(ctx) != "EchoHandler.Join" || selector.HashKey(ctx) != "room-42" {
			t.Fatal("missing routing context")
		}
		return nodes[len(nodes)-1], nil
	}))
	if got := node(key, custom); got != "b" {
		t.Fatal(got)
	}
}
