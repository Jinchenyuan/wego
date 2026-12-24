package direct

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

func registeredServer(t *testing.T, r discovery.Registry, id string, names ...string) *Server {
	t.Helper()
	s := NewMuxServer(WithRegistry(r), WithInstanceID(id), WithAdvertiseAddress(loopback))
	for _, name := range names {
		must(t, Register(s, name, "echo", codec.JSON, echo[int]))
	}
	return s
}

func TestRegistryLifecycle(t *testing.T) {
	var r discovery.Memory
	ctx := t.Context()
	old, err := r.Register(ctx, discovery.Instance{Service: "z", ID: "one", Address: "localhost:42"})
	must(t, err)
	s := registeredServer(t, &r, "one", "a", "z")
	if err := s.Start(ctx, loopback); !errors.Is(err, discovery.ErrConflict) {
		t.Fatal(err)
	}
	must(t, s.Stop(ctx))
	must(t, old.Err())
	must(t, old.Close(ctx))
	// Reuse both the listener and the ID after the partial startup.
	retry := registeredServer(t, &r, "one", "a", "z")
	must(t, retry.Start(ctx, s.Addr().String()))
	defer retry.Stop(ctx)
	must(t, retry.RegistrationError())
	c := serviceClient(t, &r)
	for _, name := range []string{"a", "z"} {
		ns, err := c.Instances(ctx, name)
		must(t, err)
		if len(ns) != 1 || ns[0].ID != "one" || ns[0].Address != retry.Addr().String() {
			t.Fatal(ns)
		}
		var got int
		must(t, c.Call(ctx, name, "echo", 42, &got))
		if got != 42 {
			t.Fatal(got)
		}
	}
	must(t, retry.Stop(ctx))
	if !errors.Is(retry.RegistrationError(), ErrClosed) {
		t.Fatal("stopped server still ready")
	}
	eventually(t, func() bool {
		for _, name := range []string{"a", "z"} {
			ns, err := c.Instances(ctx, name)
			if err != nil || len(ns) != 0 {
				return false
			}
		}
		return true
	})
}

func TestRegistryValidation(t *testing.T) {
	r := &discovery.Memory{}
	for _, s := range []*Server{NewServer(WithRegistry(r)), NewMuxServer(WithRegistry(r)), registeredServer(t, nil, "a", "svc"), registeredServer(t, (*discovery.Memory)(nil), "a", "svc")} {
		if err := s.Start(t.Context(), loopback); !errors.Is(err, ErrRegistration) {
			t.Fatal(err)
		}
	}
	if _, err := NewServiceClient((*discovery.Memory)(nil)); err == nil {
		t.Fatal("nil resolver")
	}
	s := NewMuxServer(WithRegistry(r), WithAdvertiseAddress("0.0.0.0:0"))
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	if err := s.Start(t.Context(), loopback); !errors.Is(err, discovery.ErrInvalidInstance) {
		t.Fatal(err)
	}
	good := NewMuxServer(WithRegistry(r), WithAdvertiseAddress("host.example:0"))
	must(t, Register(good, "svc", "echo", codec.JSON, echo[int]))
	must(t, good.Start(t.Context(), loopback))
	defer good.Stop(t.Context())
	_, port, err := net.SplitHostPort(good.Addr().String())
	must(t, err)
	nodes, err := serviceClient(t, r).Instances(t.Context(), "svc")
	must(t, err)
	if len(nodes) != 1 || nodes[0].ID == "" || nodes[0].Address != "host.example:"+port {
		t.Fatal(nodes)
	}
}

type blockingRegistry struct{ entered chan struct{} }

func (r blockingRegistry) Register(ctx context.Context, _ discovery.Instance) (discovery.Registration, error) {
	close(r.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestStopDuringPublish(t *testing.T) {
	r := blockingRegistry{make(chan struct{})}
	s := registeredServer(t, r, "one", "svc")
	result := make(chan error, 1)
	go func() { result <- s.Start(t.Context(), loopback) }()
	waitFor(t, r.entered)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	must(t, s.Stop(ctx))
	if err := waitFor(t, result); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
