package direct

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

func TestInterceptorLifecycle(t *testing.T) {
	for _, mode := range []string{"serial", "pool", "service"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			record := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
			type tag struct{}
			hook := func(name string, server bool) rpc.Interceptor {
				return func(ctx context.Context, info rpc.CallInfo) (context.Context, rpc.Finish, error) {
					if info.Server != server || info.Method != "echo" || info.Service != "svc" || info.Codec != codec.JSON {
						t.Error(info)
					}
					if _, ok := ctx.Deadline(); !ok {
						t.Error("missing deadline")
					}
					if server && rpc.Metadata(ctx)["k"] != "v" {
						t.Error("missing metadata")
					}
					record(name)
					return context.WithValue(ctx, tag{}, name), func(err error) { record(name + ":" + Status(err)) }, nil
				}
			}
			reg := &discovery.Memory{}
			opt := WithServerInterceptor(hook("s1", true), hook("s2", true))
			s := NewMuxServer(opt, WithRegistry(reg))
			if mode == "serial" {
				s = NewServer(opt)
			}
			must(t, Register(s, "svc", "echo", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
				if ctx.Value(tag{}) != "s2" {
					t.Error("missing handler context")
				}
				record("invoke")
				return n, nil
			}))
			clientOpt := WithClientInterceptor(hook("c1", false), hook("c2", false))
			var c rpc.Client
			switch mode {
			case "serial":
				c = start(t, s, clientOpt)
			case "pool":
				c = startMux(t, s, clientOpt)
			default:
				must(t, s.Start(t.Context(), loopback))
				defer s.Stop(t.Context())
				c = serviceClient(t, reg, clientOpt)
			}
			var got int
			must(t, c.Call(t.Context(), "svc", "echo", 42, &got, rpc.WithMetadata(map[string]string{"k": "v"})))
			mu.Lock()
			defer mu.Unlock()
			if got != 42 || !slices.Equal(events, []string{"c1", "c2", "s1", "s2", "invoke", "s2:ok", "s1:ok", "c2:ok", "c1:ok"}) {
				t.Fatal(got, events)
			}
		})
	}
}

func TestInterceptorRejection(t *testing.T) {
	var invoked atomic.Int32
	var completed atomic.Int32
	outer := func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		return ctx, func(err error) { completed.Add(1) }, nil
	}
	check := func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		switch Metadata(ctx)["action"] {
		case "deny":
			return ctx, nil, &Error{Code: "permission_denied", Message: "private"}
		case "panic":
			panic("private")
		case "bad":
			return nil, nil, nil
		case "detach":
			return context.WithoutCancel(ctx), nil, nil
		case "finish":
			return ctx, func(error) { panic("private") }, nil
		}
		return ctx, nil, nil
	}
	s := NewMuxServer(WithServerInterceptor(outer, check))
	must(t, Register(s, "svc", "echo", codec.JSON, func(ctx context.Context, n *int) (*int, error) { invoked.Add(1); return n, nil }))
	p := startMux(t, s)
	for action, want := range map[string]string{"deny": "permission_denied", "panic": "internal", "bad": "internal", "detach": "internal", "finish": "ok"} {
		err := p.Call(t.Context(), "svc", "echo", 1, new(int), rpc.WithMetadata(map[string]string{"action": action}))
		if want == "ok" {
			must(t, err)
		} else {
			checkCode(t, err, want)
		}
	}
	if completed.Load() != 5 || invoked.Load() != 1 {
		t.Fatal(completed.Load(), invoked.Load())
	}
}

func TestInterceptorBeforeDiscovery(t *testing.T) {
	rejected := errors.New("client veto")
	var count int
	c := serviceClient(t, watchFunc(func(context.Context, string, func([]discovery.Instance)) error {
		t.Error("unexpected discovery")
		return nil
	}), WithClientInterceptor(func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		return ctx, func(err error) {
			if err != rejected {
				t.Error(err)
			}
			count++
		}, rejected
	}))
	if err := c.Call(t.Context(), "svc", "m", 0, new(int)); err != rejected || count != 1 {
		t.Fatal(err, count)
	}
}

func TestInterceptorDeadline(t *testing.T) {
	var r discovery.Memory
	entered := make(chan struct{}, 1)
	c := serviceClient(t, &r, WithClientInterceptor(func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		<-ctx.Done()
		return ctx, func(error) { entered <- struct{}{} }, nil
	}))
	err := c.Call(t.Context(), "svc", "m", 0, new(int), rpc.WithTimeout(10*time.Millisecond))
	if err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	waitFor(t, entered)
}

func TestInterceptorShortensWireBudget(t *testing.T) {
	// The shortened caller deadline must also reach the handler, even when
	// the original request timeout is much longer.
	short := func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		return ctx, func(error) { cancel() }, nil
	}
	s := NewMuxServer()
	must(t, Register(s, "svc", "budget", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
		until, ok := ctx.Deadline()
		if !ok || time.Until(until) > 1100*time.Millisecond {
			t.Error("wire budget was extended")
		}
		return n, nil
	}))
	p := startMux(t, s, WithClientInterceptor(short))
	must(t, p.Call(t.Context(), "svc", "budget", 1, new(int)))
}

func TestInterceptorPanicReleasesEarlierHooks(t *testing.T) {
	var done bool
	first := func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		return ctx, func(err error) { done = err == ErrInterceptor }, nil
	}
	broken := func(context.Context, rpc.CallInfo) (context.Context, rpc.Finish, error) { panic("private") }
	c := serviceClient(t, &discovery.Memory{}, WithClientInterceptor(first, broken))
	if err := c.Call(t.Context(), "svc", "m", 0, new(int)); err != ErrInterceptor || !done {
		t.Fatal(err, done)
	}
}
