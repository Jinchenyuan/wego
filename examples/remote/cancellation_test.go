package remoteexample

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/examples/remote/internal/detail"
	"github.com/Jinchenyuan/wego/transport/micro"
	"go-micro.dev/v5/client"
	microjson "go-micro.dev/v5/codec/json"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/transport"
)

// Delay the physical dial until the proxy has returned and its caller
// has reused the input. A canceled call must never reach Send.
type blockedDial struct {
	transport.Transport
	started, release, closed chan struct{}
	sent                     atomic.Int32
}

func (d *blockedDial) Dial(string, ...transport.DialOption) (transport.Client, error) {
	close(d.started)
	<-d.release
	return &cancelConn{d: d}, nil
}

type cancelConn struct {
	transport.Client
	d *blockedDial
}

func (c *cancelConn) Send(*transport.Message) error {
	c.d.sent.Add(1)
	return errors.New("unexpected send")
}

func (c *cancelConn) Close() error {
	close(c.d.closed)
	return nil
}

func TestOrdersCancelDuringDial(t *testing.T) {
	for _, native := range []bool{false, true} {
		name := "wego"
		if native {
			name = "native-json"
		}
		t.Run(name, func(t *testing.T) {
			reg := registry.NewMemoryRegistry()
			if err := reg.Register(&registry.Service{Name: "orders", Nodes: []*registry.Node{{Id: "test", Address: "127.0.0.1:1", Metadata: map[string]string{"protocol": "mucp"}}}}); err != nil {
				t.Fatal(err)
			}
			caller := micro.NewMicroServer(micro.WithRegistry(reg))
			defer caller.Stop(context.Background())
			c, err := caller.RemoteClient()
			if err != nil {
				t.Fatal(err)
			}
			d := &blockedDial{Transport: c.Options().Transport, started: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
			release := sync.OnceFunc(func() { close(d.release) })
			defer release()
			opts := []client.Option{client.Transport(d)}
			if native {
				opts = append(opts, client.Codec("application/json", microjson.NewCodec))
			}
			if err := c.Init(opts...); err != nil {
				t.Fatal(err)
			}
			p, err := detail.NewDetails(caller)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			order := detailedOrder()
			done := make(chan error, 1)
			go func() { _, err := p.Preview(ctx, order); done <- err }()
			select {
			case <-d.started:
			case err := <-done:
				t.Fatalf("failed before dial: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("did not dial")
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("canceled call succeeded")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("cancellation blocked by dial")
			}
			order.Items[0].SKU = "changed after return"
			release()
			select {
			case <-d.closed:
			case <-time.After(3 * time.Second):
				t.Fatal("connection not released")
			}
			if d.sent.Load() != 0 {
				t.Fatal("request sent after cancellation")
			}
		})
	}
}
