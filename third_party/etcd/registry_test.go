package etcd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go-micro.dev/v5/registry"
)

func testController(t *testing.T) *Ctl {
	t.Helper()
	addr := os.Getenv("WEGO_TEST_ETCD")
	if addr == "" {
		t.Skip("set WEGO_TEST_ETCD to a dedicated test instance")
	}
	c, err := NewCtl(ClientConfig{}, WithEndpoints([]string{addr}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestEtcdRegistry(t *testing.T) {
	c := testController(t)
	r := c.Registry()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	name := "wego/tests-" + uuid.NewString()
	node := &registry.Node{Id: "orders/one", Address: "127.0.0.1:12345"}
	s := &registry.Service{Name: name, Version: "v1", Nodes: []*registry.Node{node}}
	w, err := r.Watch(registry.WatchService(name), registry.WatchContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	check := func(action string) {
		t.Helper()
		ev, err := w.Next()
		if err != nil || ev.Action != action || ev.Service.Name != name || len(ev.Service.Nodes) != 1 || ev.Service.Nodes[0].Address != node.Address {
			t.Fatalf("want %s, got %+v, %v", action, ev, err)
		}
	}
	ttl := registry.RegisterTTL(5 * time.Second)
	if err := r.Register(s, ttl); err != nil {
		t.Fatal(err)
	}
	check("create")
	key := "/micro/registry/wego-" + name[len("wego/"):] + "/orders-one"
	lease := func() int64 {
		t.Helper()
		resp, err := c.Get(ctx, key)
		if err != nil || len(resp.Kvs) != 1 || resp.Kvs[0].Lease == 0 {
			t.Fatalf("registration %s: %v, %v", key, resp, err)
		}
		return resp.Kvs[0].Lease
	}
	first := lease()
	node.Address = "127.0.0.1:12346"
	if err := r.Register(s, ttl); err != nil {
		t.Fatal(err)
	}
	check("update")
	if lease() != first {
		t.Fatal("allocated a new lease on refresh")
	}
	if err := r.Deregister(s); err != nil {
		t.Fatal(err)
	}
	check("delete")
	w.Stop()
	if _, err := w.Next(); !errors.Is(err, registry.ErrWatcherStopped) {
		t.Fatalf("after stop: %v", err)
	}
	if _, err := r.GetService(name); !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("after deregister: %v", err)
	}
	// The registry must not close the controller borrowed from Mesa.
	if _, err := c.Get(ctx, key); err != nil {
		t.Fatal(err)
	}
}

func TestEtcdRegistryVersions(t *testing.T) {
	c := testController(t)
	r := c.Registry()
	name := "wego-versions-" + uuid.NewString()
	for i, version := range []string{"v1", "v1", "v2"} {
		n := &registry.Node{Id: fmt.Sprintf("test-%d", i)}
		s := &registry.Service{Name: name, Version: version, Nodes: []*registry.Node{n}}
		if err := r.Register(s); err != nil {
			t.Fatal(err)
		}
		defer r.Deregister(s)
	}
	for _, list := range []func() ([]*registry.Service, error){
		func() ([]*registry.Service, error) { return r.GetService(name) },
		func() ([]*registry.Service, error) { return r.ListServices() },
	} {
		all, err := list()
		if err != nil {
			t.Fatal(err)
		}
		count := map[string]int{}
		for _, s := range all {
			if s.Name == name {
				count[s.Version] = len(s.Nodes)
			}
		}
		if count["v1"] != 2 || count["v2"] != 1 {
			t.Fatal(count)
		}
	}
}

func TestEtcdRegistryClientLifetime(t *testing.T) {
	c := testController(t)
	r := c.Registry().(*serviceRegistry)
	name := "wego-close-" + uuid.NewString()
	s := &registry.Service{Name: name, Nodes: []*registry.Node{{Id: "one"}}}
	if err := r.Register(s, registry.RegisterTTL(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	session := r.registrations[nodeKey(name, "one")].session
	w, err := r.Watch(registry.WatchService(name))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	done := make(chan error, 1)
	go func() { _, err := w.Next(); done <- err }()
	c.Close()
	select {
	case <-session.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("leaked keepalive")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected watch shutdown")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not stop")
	}
	if c.client.Ctx().Err() == nil {
		t.Fatal("client not closed")
	}
}

func TestEtcdRegistryReplacement(t *testing.T) {
	c := testController(t)
	for _, ttl := range []time.Duration{0, 5 * time.Second} {
		t.Run(ttl.String(), func(t *testing.T) {
			first, second := c.Registry(), c.Registry()
			node := &registry.Node{Id: "stable", Address: "first"}
			s := &registry.Service{Name: "replace-" + uuid.NewString(), Nodes: []*registry.Node{node}}
			if err := first.Register(s, registry.RegisterTTL(ttl)); err != nil {
				t.Fatal(err)
			}
			defer first.Deregister(s)
			node.Address = "second"
			if err := second.Register(s, registry.RegisterTTL(ttl)); err != nil {
				t.Fatal(err)
			}
			defer second.Deregister(s)
			for range 2 {
				if err := first.Deregister(s); err != nil {
					t.Fatal(err)
				}
			}
			list, err := second.GetService(s.Name)
			if err != nil || len(list) != 1 || len(list[0].Nodes) != 1 || list[0].Nodes[0].Address != "second" {
				t.Fatalf("replacement lost: %v %v", list, err)
			}
		})
	}
}
