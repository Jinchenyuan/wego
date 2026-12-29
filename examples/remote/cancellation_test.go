package remoteexample_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/internal/rpctest/detail"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

type blockedDiscovery struct {
	discovery.Memory
	started chan struct{}
}

func (r *blockedDiscovery) Watch(ctx context.Context, _ string, _ func([]discovery.Instance)) error {
	close(r.started)
	<-ctx.Done()
	return ctx.Err()
}

// A blocked initial lookup must release the caller's arguments on cancel or shutdown.
func TestOrdersBlockedDiscovery(t *testing.T) {
	for _, mode := range []string{"cancel", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			reg := &blockedDiscovery{started: make(chan struct{})}
			m := rpctest.NewMesa(t, wego.WithWegoRPCRegistry(reg))
			proxy, err := detail.NewDetails(m)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			order := rpctest.NewDetailedOrder()
			done := make(chan error, 1)
			go func() { _, err := proxy.Preview(ctx, order); done <- err }()
			select {
			case <-reg.started:
			case err := <-done:
				t.Fatalf("failed before discovery: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("discovery did not start")
			}
			want := context.Canceled
			if mode == "cancel" {
				cancel()
			} else {
				want = direct.ErrClosed
				if err := m.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatal(err)
				}
				order.Items[0].SKU = "changed after return"
			case <-time.After(3 * time.Second):
				t.Fatal("call still blocked")
			}
		})
	}
}
