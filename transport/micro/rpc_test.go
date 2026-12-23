package micro

import (
	"context"
	"errors"
	"io"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"go-micro.dev/v5/client"
	microerrors "go-micro.dev/v5/errors"
	"go-micro.dev/v5/metadata"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/server"
	"go-micro.dev/v5/transport"
	"go-micro.dev/v5/transport/headers"
)

func TestRPCRequestID(t *testing.T) {
	for _, keys := range [][]string{{"Micro-ID"}, {"Micro-Id"}, {"micro-id"}, {"mIcRo-iD", "Micro-ID"}} {
		h := map[string]string{headers.Endpoint: "Orders.Get", "Traceparent": "trace"}
		for _, key := range keys {
			h[key] = "0"
		}
		if err := prepareRPC(h); err != nil || h[headers.ID] != "0" || h["Traceparent"] != "trace" || len(h) != 3 {
			t.Errorf("keys %v produced %v, %v", keys, h, err)
		}
	}
	for _, h := range []map[string]string{
		{headers.Request: "orders"},
		{headers.Method: "Orders.Get", "Micro-Id": "  "},
		{"X-Micro-Endpoint": "Orders.Get", "Micro-Id": "1", headers.ID: "2"},
		{headers.Protocol: "mucp", "Micro-Id": ""},
	} {
		if err := prepareRPC(h); err == nil {
			t.Errorf("accepted invalid headers %v", h)
		}
	}
}

func TestRPCBypass(t *testing.T) {
	for _, h := range []map[string]string{
		{}, {headers.Stream: "1", headers.Method: "Watch"},
		{"X-Micro-Stream": "2", headers.Request: "orders"},
		{headers.Message: "events", headers.Request: "orders"},
		{headers.Target: "legacy", headers.Method: "Get"},
	} {
		h["Timeout"] = "1000"
		original := maps.Clone(h)
		h[strings.ToLower(deadlineHeader)] = "123:0"
		if err := prepareRPC(h); err != nil || !maps.Equal(h, original) {
			t.Errorf("bypass changed %v to %v, %v", original, h, err)
		}
	}
}

type testRPCRequest struct {
	server.Request
	h map[string]string
}

func (testRPCRequest) Stream() bool                { return false }
func (r testRPCRequest) Header() map[string]string { return r.h }

func TestRPCDeadlineLifetime(t *testing.T) {
	for _, path := range []string{"success", "error", "panic"} {
		t.Run(path, func(t *testing.T) {
			h := map[string]string{headers.Request: "orders", "Micro-Id": "42", "Timeout": "5000000000",
				deadlineHeader: "123:0", "Traceparent": "trace"}
			before := time.Now()
			if err := prepareRPC(h); err != nil || h["Timeout"] != "" {
				t.Fatalf("prepareRPC: %v, %v", h, err)
			}
			after := time.Now()
			md := metadata.Metadata(maps.Clone(h))
			md["Local"] = "server"
			parent := metadata.NewContext(t.Context(), md)
			var captured context.Context
			failure := errors.New("handler failed")
			handler := new(rpcHandlers).withRPCDeadline(func(ctx context.Context, req server.Request, _ any) error {
				captured = ctx
				d, ok := ctx.Deadline()
				if !ok || d.Before(before.Add(5*time.Second)) || d.After(after.Add(5*time.Second)) {
					t.Fatalf("deadline %v outside receive window", d)
				}
				fields, _ := metadata.FromContext(ctx)
				for _, values := range []map[string]string{req.Header(), fields} {
					if values[deadlineHeader] != "" || values["Timeout"] != "5000000000" ||
						values["Traceparent"] != "trace" || values[headers.ID] != "42" {
						t.Fatalf("unexpected headers: %v", values)
					}
				}
				if fields["Local"] != "server" || ctx.Err() != nil {
					t.Fatal("lost request metadata or canceled early")
				}
				switch path {
				case "error":
					return failure
				case "panic":
					panic(failure)
				}
				return nil
			})
			defer func() {
				if caught := recover(); (path == "panic" && caught != failure) || (path != "panic" && caught != nil) {
					t.Errorf("unexpected panic: %v", caught)
				}
				if captured == nil || captured.Err() != context.Canceled || parent.Err() != nil {
					t.Error("request was not canceled independently at handler exit")
				}
			}()
			err := handler(parent, testRPCRequest{h: h}, nil)
			if (path == "error" && err != failure) || (path == "success" && err != nil) {
				t.Errorf("unexpected handler result: %v", err)
			}
		})
	}
}

func TestRPCDeadlineBoundaries(t *testing.T) {
	for _, raw := range []string{"", "-1", "1s", "9223372036854775808"} {
		h := map[string]string{headers.Request: "orders", headers.ID: "7", "Timeout": raw}
		if err := prepareRPC(h); err == nil {
			t.Errorf("accepted timeout %q", raw)
		}
	}
	parent, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, raw := range []string{"", "0", "5000000000"} {
		h := map[string]string{headers.Request: "orders", headers.ID: "7", deadlineHeader: "1:0"}
		if raw != "" {
			h["Timeout"] = raw
		}
		if err := prepareRPC(h); err != nil {
			t.Fatal(err)
		}
		called := false
		err := new(rpcHandlers).withRPCDeadline(func(ctx context.Context, _ server.Request, _ any) error {
			called = true
			want, _ := parent.Deadline()
			if got, ok := ctx.Deadline(); !ok || !got.Equal(want) || ctx.Err() != nil {
				t.Errorf("changed parent deadline or canceled early for timeout %q", raw)
			}
			return nil
		})(parent, testRPCRequest{h: h}, nil)
		if raw == "0" {
			if called || err == nil || microerrors.FromError(err).Code != 408 {
				t.Errorf("expired request: called=%t, err=%v", called, err)
			}
		} else if !called || err != nil {
			t.Errorf("timeout %q: called=%t, err=%v", raw, called, err)
		}
	}
}

type errorSocket struct{ transport.Socket }

func (errorSocket) Recv(*transport.Message) error { return io.EOF }
func (errorSocket) Send(*transport.Message) error { return io.ErrClosedPipe }

func TestRPCSocketErrors(t *testing.T) {
	s := rpcSocket{errorSocket{}}
	msg := &transport.Message{Header: map[string]string{headers.Request: "orders", deadlineHeader: "1:2"}}
	if err := s.Recv(msg); err != io.EOF {
		t.Fatal(err)
	}
	if err := s.Send(msg); err != io.ErrClosedPipe || msg.Header[deadlineHeader] != "" {
		t.Fatalf("send: %v, %v", msg.Header, err)
	}
}

func TestRPCResponseID(t *testing.T) {
	s := rpcSocket{errorSocket{}}
	for _, tc := range []struct{ endpoint, alias, want string }{
		{"", "42", ""},
		{"", "other", "other"},
		{"Orders.Watch", "42", "42"},
	} {
		h := map[string]string{headers.ID: "42", "X-Micro-ID": tc.alias, headers.ContentType: "application/json"}
		if tc.endpoint != "" {
			h[headers.Endpoint] = tc.endpoint
		}
		_ = s.Send(&transport.Message{Header: h})
		if h[headers.ID] != "42" || h["X-Micro-ID"] != tc.want {
			t.Errorf("unexpected response headers %v", h)
		}
	}
}

func BenchmarkPrepareRPC(b *testing.B) {
	h := map[string]string{headers.Endpoint: "Orders.Get", headers.Request: "orders",
		headers.Method: "Orders.Get", "Content-Type": "application/json", "Accept": "application/json"}
	b.ReportAllocs()
	for b.Loop() {
		delete(h, headers.ID)
		delete(h, deadlineHeader)
		h["Micro-Id"] = "123"
		h["Timeout"] = "5000000000"
		if err := prepareRPC(h); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCallDeadlineAfterSelection(t *testing.T) {
	var calls int
	var got time.Duration
	var configured time.Duration
	call := withCallDeadline(func(ctx context.Context, _ *registry.Node, _ client.Request, _ any, opts client.CallOptions) error {
		calls++
		if opts.ConnectionTimeout != configured {
			t.Fatalf("changed the codec timeout to %v", opts.ConnectionTimeout)
		}
		got = configured
		if raw, ok := metadata.Get(ctx, budgetHeader); ok {
			ns, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			got = time.Duration(ns)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	d, _ := ctx.Deadline()
	for _, limit := range []time.Duration{0, 100 * time.Millisecond, 3 * time.Second} {
		configured = limit
		opts := client.CallOptions{ConnectionTimeout: limit}
		before := time.Until(d)
		if err := call(ctx, nil, nil, nil, opts); err != nil {
			t.Fatal(err)
		}
		after := time.Until(d)
		if limit == 0 {
			limit = client.DefaultConnectionTimeout
		}
		if got < min(after, limit) || got > min(before, limit) {
			t.Fatalf("limit %v, remaining %v to %v, sent %v", limit, before, after, got)
		}
	}
	cancel()
	err := call(ctx, nil, nil, nil, client.CallOptions{})
	if err == nil || microerrors.FromError(err).Code != 408 || calls != 3 {
		t.Fatalf("canceled after selection: %v, %d calls", err, calls)
	}
}

func TestRPCBudgetOnlyShortensTimeout(t *testing.T) {
	for _, tc := range []struct{ timeout, budget, want string }{
		{"100", "200", "100"}, {"100", "25", "25"}, {"", "20", "20"},
		{"100", "0", "0"}, {"100", "-1", ""}, {"100", "9223372036854775808", ""},
	} {
		h := map[string]string{headers.Endpoint: "Orders.Get", headers.ID: "1", budgetHeader: tc.budget}
		if tc.timeout != "" {
			h["Timeout"] = tc.timeout
		}
		err := prepareRPC(h)
		if tc.want == "" {
			if err == nil {
				t.Fatalf("invalid budget accepted: %+v", tc)
			}
			continue
		}
		if err != nil || h[budgetHeader] != "" || !strings.HasSuffix(h[deadlineHeader], ":"+tc.want) {
			t.Fatalf("%+v: %v, %v", tc, h, err)
		}
	}
}
