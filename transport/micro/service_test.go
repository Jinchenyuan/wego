package micro

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	goMicro "go-micro.dev/v5"
	"go-micro.dev/v5/broker"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/server"
)

func TestServiceLifecycle(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	s := NewMicroServer(WithRegistry(reg), WithServiceScheme(ServiceScheme{Name: "lifecycle"}))
	other := NewMicroServer(WithRegistry(registry.NewMemoryRegistry()))
	defer other.Stop(t.Context())
	defer s.Stop(t.Context())
	first, err := s.RemoteClient()
	if err != nil {
		t.Fatal(err)
	}
	second, err := other.RemoteClient()
	if err != nil {
		t.Fatal(err)
	}
	if first.Options().Selector == second.Options().Selector || first.Options().Selector.Options().Registry != reg {
		t.Fatal("service selectors are not isolated")
	}
	if err := s.RegisterHandler(func(svc goMicro.Service) error {
		c, err := s.RemoteClient()
		if err != nil || c != svc.Client() {
			t.Fatal("client was not reused")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if err := s.Start(t.Context()); err != nil {
				t.Error(err)
			}
			if c, err := s.RemoteClient(); err != nil || c != first {
				t.Error("client changed")
			}
		})
	}
	wg.Wait()
	if err := s.RegisterHandler(func(goMicro.Service) error { return nil }); err == nil {
		t.Fatal("registered after start")
	}
	for range 10 {
		wg.Go(func() {
			if err := s.Stop(t.Context()); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := s.Start(t.Context()); err != nil && !errors.Is(err, ErrStopped) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, err := s.RemoteClient(); !errors.Is(err, ErrStopped) {
		t.Fatalf("client after stop: %v", err)
	}
	if err := s.Start(context.Background()); !errors.Is(err, ErrStopped) {
		t.Fatalf("restart: %v", err)
	}
	if nodes, _ := reg.GetService("lifecycle"); len(nodes) != 0 {
		t.Fatal("service left registered")
	}
}

type failingBroker struct {
	broker.Broker
	err error
}

func (b failingBroker) Connect() error { return b.err }

func TestRPCBrokerFailureReleasesListener(t *testing.T) {
	s := NewMicroServer(WithRegistry(registry.NewMemoryRegistry()), WithServiceScheme(ServiceScheme{Name: "failed"}))
	defer s.Stop(context.Background())
	failure := errors.New("broker unavailable")
	if err := s.RegisterHandler(func(svc goMicro.Service) error {
		return svc.Server().Init(server.Address("127.0.0.1:0"), server.Broker(failingBroker{svc.Options().Broker, failure}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("start: %v", err)
	}
	addr := s.service.Server().Options().Address
	if addr == "127.0.0.1:0" {
		t.Fatal("did not reach the broker after binding")
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestRPCSameNameInstances(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	start := func() *Service {
		s := NewMicroServer(WithRegistry(reg), WithServiceScheme(ServiceScheme{Name: "orders"}))
		t.Cleanup(func() { _ = s.Stop(context.Background()) })
		if err := s.RegisterHandler(func(svc goMicro.Service) error { return svc.Server().Init(server.Address("127.0.0.1:0")) }); err != nil {
			t.Fatal(err)
		}
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first, second := start(), start()
	nodes, err := reg.GetService("orders")
	if err != nil || len(nodes) != 1 || len(nodes[0].Nodes) != 2 {
		t.Fatalf("expected two distinct registrations: %v %v", nodes, err)
	}
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	nodes, err = reg.GetService("orders")
	if err != nil || len(nodes) != 1 || len(nodes[0].Nodes) != 1 || nodes[0].Nodes[0].Address != second.service.Server().Options().Address {
		t.Fatalf("lost sibling after stop: %v %v", nodes, err)
	}
}

func TestRPCExplicitInstanceID(t *testing.T) {
	s := NewMicroServer(WithRegistry(registry.NewMemoryRegistry()), WithServiceScheme(ServiceScheme{Name: "orders", InstanceID: "worker-3"}))
	defer s.Stop(context.Background())
	if _, err := s.RemoteClient(); err != nil {
		t.Fatal(err)
	}
	if got := s.service.Server().Options().Id; got != "worker-3" {
		t.Fatalf("instance ID = %q", got)
	}
}
