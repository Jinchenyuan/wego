package remoteexample

import (
	"context"
	"errors"
	"testing"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

type trackedRegistry struct {
	discovery.Memory
	handles map[string]discovery.Registration
}

func (r *trackedRegistry) Register(ctx context.Context, n discovery.Instance) (discovery.Registration, error) {
	h, err := r.Memory.Register(ctx, n)
	if err == nil {
		r.handles[n.ID] = h
	}
	return h, err
}

func TestMesaRPCReadiness(t *testing.T) {
	reg := &trackedRegistry{handles: make(map[string]discovery.Registration)}
	server := func(id string) *wego.Mesa {
		m := rpcMesa(t, wego.WithWegoRPCRegistry(reg), wego.WithServiceScheme(wego.ServiceScheme{InstanceID: id}))
		if err := RegisterOrdersRemote(m, OrdersService{}); err != nil {
			t.Fatal(err)
		}
		startMesa(t, m)
		return m
	}
	first, second := server("one"), server("two")
	for _, m := range []*wego.Mesa{first, second} {
		if ready := m.Readiness(t.Context()); !ready.OK || !ready.Checks["rpc"].OK {
			t.Fatal(ready)
		}
	}
	if err := reg.handles["two"].Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !first.Readiness(t.Context()).OK || second.Readiness(t.Context()).OK || !second.Liveness().OK {
		t.Fatal("registration health is not local to the provider")
	}
}

func TestOrdersClientShutdown(t *testing.T) {
	for _, running := range []bool{false, true} {
		caller := rpcMesa(t, wego.WithWegoRPCRegistry(&discovery.Memory{}))
		proxy, err := NewOrdersRemote(caller)
		if err != nil {
			t.Fatal(err)
		}
		if running {
			startMesa(t, caller)
		}
		if err := caller.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := proxy.Get(t.Context(), "after"); !errors.Is(err, direct.ErrClosed) {
			t.Fatal(err)
		}
		if _, err := caller.RPCClient(); !errors.Is(err, direct.ErrClosed) {
			t.Fatal(err)
		}
	}
}
