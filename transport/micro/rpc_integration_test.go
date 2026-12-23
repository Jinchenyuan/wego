package micro

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	goMicro "go-micro.dev/v5"
	"go-micro.dev/v5/client"
	"go-micro.dev/v5/metadata"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/selector"
	"go-micro.dev/v5/server"
	"go-micro.dev/v5/transport"
	"go-micro.dev/v5/transport/headers"
)

type RPCProbe struct {
	calls   chan context.Context
	release chan struct{}
}

func (p *RPCProbe) Echo(ctx context.Context, req *string, rsp *string) error {
	p.calls <- ctx
	if *req == "block" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.release:
		}
	}
	*rsp = *req
	return nil
}

func (*RPCProbe) Watch(ctx context.Context, stream server.Stream) error {
	if _, ok := ctx.Deadline(); !ok || stream.Context() != ctx {
		return errors.New("missing native stream deadline")
	}
	for {
		var value string
		if err := stream.Recv(&value); err != nil {
			return err
		}
		if err := stream.Send(&value); err != nil {
			return err
		}
	}
}

func startRPCProbe(t *testing.T) (*Service, *RPCProbe) {
	t.Helper()
	s := NewMicroServer(WithRegistry(registry.NewMemoryRegistry()), WithServiceScheme(ServiceScheme{Name: "probe"}))
	t.Cleanup(func() {
		if err := s.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := s.RegisterHandler(func(svc goMicro.Service) error {
		return svc.Server().Init(server.Address("127.0.0.1:0"))
	}); err != nil {
		t.Fatal(err)
	}
	probe := &RPCProbe{calls: make(chan context.Context, 2), release: make(chan struct{})}
	if err := s.RegisterRemote(probe); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, probe
}

func TestRPCStopWithActiveRequest(t *testing.T) {
	for _, mode := range []string{"drain", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			s, probe := startRPCProbe(t)
			addr := s.service.Server().Options().Address
			c := s.service.Client()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			call := func(value string) error {
				req := c.NewRequest("probe", "RPCProbe.Echo", &value, client.WithContentType("application/json"))
				var got string
				err := c.Call(ctx, req, &got, client.WithAddress(addr), client.WithRetries(0))
				if err == nil && got != value {
					return errors.New("wrong response")
				}
				return err
			}
			result := make(chan error, 1)
			go func() { result <- call("block") }()
			var active context.Context
			select {
			case active = <-probe.calls:
			case err := <-result:
				t.Fatalf("call returned before dispatch: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			shutdown := ctx
			if mode == "deadline" {
				var stop context.CancelFunc
				shutdown, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
			}
			done := make(chan error, 1)
			go func() { done <- s.Stop(shutdown) }()
			for {
				_, err := s.opts.reg.GetService("probe")
				if errors.Is(err, registry.ErrNotFound) {
					break
				}
				if ctx.Err() != nil {
					t.Fatal("service not deregistered")
				}
				time.Sleep(time.Millisecond)
			}
			if mode == "drain" {
				select {
				case err := <-done:
					close(probe.release)
					t.Fatalf("stop returned before handler finished: %v", err)
				case <-time.After(20 * time.Millisecond):
				}
				close(probe.release)
			}
			select {
			case err := <-done:
				if (mode == "deadline" && !errors.Is(err, context.DeadlineExceeded)) || (mode == "drain" && err != nil) {
					t.Fatalf("stop: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("stop blocked")
			}
			if active.Err() != context.Canceled {
				t.Fatalf("handler still active: %v", active.Err())
			}
			if err := <-result; (mode == "drain") != (err == nil) {
				t.Fatalf("in-flight call: %v", err)
			}
			if err := call("after"); err == nil || len(probe.calls) != 0 {
				t.Fatal("dispatched a new call on a pooled connection after stop")
			}
			l, err := net.Listen("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			l.Close()
			if err := s.Stop(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRPCThroughService(t *testing.T) {
	t.Run("direct", func(t *testing.T) { testRPCThroughService(t, true) })
	t.Run("native", func(t *testing.T) { testRPCThroughService(t, false) })
}

func testRPCThroughService(t *testing.T, direct bool) {
	s, probe := startRPCProbe(t)
	c, err := s.RemoteClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, wrapped := c.Options().Transport.(*rpcClientTransport); !wrapped {
		t.Fatal("missing outbound HTTP adapter")
	}
	// Bound blocking reads, including stream.Recv, independently of the server.
	var tr transport.Transport = transport.NewHTTPTransport(transport.Timeout(5 * time.Second))
	if direct {
		tr = rpcOutbound(tr)
	}
	if err := c.Init(client.Transport(tr)); err != nil {
		t.Fatal(err)
	}
	ctx := metadata.NewContext(t.Context(), metadata.Metadata{deadlineHeader: "1:0", "Caller": "test"})
	var previous metadata.Metadata
	for _, value := range []string{"first", "second"} {
		req := c.NewRequest("probe", "RPCProbe.Echo", &value, client.WithContentType("application/json"))
		var got string
		if err := c.Call(ctx, req, &got, client.WithRetries(0)); err != nil || got != value {
			t.Fatalf("Echo: %q, %v", got, err)
		}
		call := <-probe.calls
		md, _ := metadata.FromContext(call)
		if _, ok := call.Deadline(); !ok || call.Err() != context.Canceled ||
			md["Timeout"] != strconv.FormatInt(int64(client.DefaultConnectionTimeout), 10) ||
			md["Caller"] != "test" || md[deadlineHeader] != "" || md["Micro-ID"] == "" {
			t.Fatalf("request context: %v, metadata: %v", call.Err(), md)
		}
		if previous != nil && (md["Remote"] != previous["Remote"] || md["Micro-ID"] == previous["Micro-ID"]) {
			t.Fatalf("expected distinct IDs on one connection: %v, %v", previous, md)
		}
		previous = md
	}

	// go-micro consumes the opening frame when routing the stream.
	req := c.NewRequest("probe", "RPCProbe.Watch", new(string), client.WithContentType("application/json"), client.StreamingRequest())
	stream, err := c.Stream(ctx, req, client.WithRetries(0), client.WithStreamTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for _, want := range []string{"one", "two"} {
		if err := stream.Send(&want); err != nil {
			t.Fatal(err)
		}
		var value string
		if err := stream.Recv(&value); err != nil || value != want {
			t.Fatalf("Watch: %q, %v", value, err)
		}
	}
}

func TestRPCBudgetAfterDiscovery(t *testing.T) {
	s, probe := startRPCProbe(t)
	c := s.service.Client()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var selected time.Duration
	strategy := selector.WithStrategy(func(services []*registry.Service) selector.Next {
		next := selector.Random(services)
		return func() (*registry.Node, error) {
			selected = time.Until(deadline)
			return next()
		}
	})
	value := "budget"
	req := c.NewRequest("probe", "RPCProbe.Echo", &value, client.WithContentType("application/json"))
	var got string
	if err := c.Call(ctx, req, &got, client.WithSelectOption(strategy), client.WithRetries(0)); err != nil {
		t.Fatal(err)
	}
	md, _ := metadata.FromContext(<-probe.calls)
	ns, err := strconv.ParseInt(md["Timeout"], 10, 64)
	if err != nil || ns <= 0 || time.Duration(ns) > selected || md[budgetHeader] != "" || md[deadlineHeader] != "" {
		t.Fatalf("remaining at selection %v, handler metadata %v", selected, md)
	}
	if _, ok := metadata.Get(ctx, budgetHeader); ok {
		t.Fatal("modified caller metadata")
	}
}

func TestRPCWireResponses(t *testing.T) {
	s, probe := startRPCProbe(t)
	tr := transport.NewHTTPTransport(transport.Timeout(5 * time.Second))
	conn, err := tr.Dial(s.service.Server().Options().Address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Exercise one keep-alive connection without the client's codec, which
	// does not validate the response ID. Include errors before dispatch.
	for i, tc := range []struct {
		method, timeout, body string
		wantError             bool
	}{
		{"Echo", "5000000000", `"first"`, false},
		{"Unknown", "5000000000", `""`, true},
		{"Echo", "5000000000", "{", true},
		{"Echo", "0", `"expired"`, true},
		{"Echo", "5000000000", `"last"`, false},
	} {
		id := strconv.Itoa(i)
		h := map[string]string{
			headers.Request: "probe", headers.Endpoint: "RPCProbe." + tc.method,
			headers.ID: id, headers.ContentType: "application/json", "Timeout": tc.timeout,
		}
		if err := conn.Send(&transport.Message{Header: h, Body: []byte(tc.body)}); err != nil {
			t.Fatal(err)
		}
		var reply transport.Message
		if err := conn.Recv(&reply); err != nil {
			t.Fatal(err)
		}
		if reply.Header["Micro-Id"] != id || reply.Header[deadlineHeader] != "" ||
			(reply.Header[headers.Error] != "") != tc.wantError {
			t.Fatalf("response for %s: %v", id, reply.Header)
		}
	}
	if len(probe.calls) != 2 {
		t.Fatalf("dispatched %d calls, want only the two valid requests", len(probe.calls))
	}
}
