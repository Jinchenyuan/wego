package guard_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/guard"
)

func TestTokenBucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit := guard.RateLimit(2, 2)
		try := func(want error) {
			t.Helper()
			if _, _, err := limit(t.Context(), rpc.CallInfo{}); err != want {
				t.Fatal(err, want)
			}
		}
		try(nil)
		try(nil)
		try(direct.ErrRateLimited)
		time.Sleep(499 * time.Millisecond)
		try(direct.ErrRateLimited)
		time.Sleep(time.Millisecond)
		try(nil)
		try(direct.ErrRateLimited)
		time.Sleep(4 * time.Second)
		try(nil)
		try(nil)
		try(direct.ErrRateLimited)
	})
}

func TestCircuitRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cb := guard.CircuitBreaker(2, time.Second)
		admit := func(method string, want error) rpc.Finish {
			t.Helper()
			_, end, err := cb(t.Context(), rpc.CallInfo{Service: "svc", Method: method})
			if err != want {
				t.Fatal(err, want)
			}
			return end
		}
		stale := admit("echo", nil)
		admit("echo", nil)(io.EOF)
		admit("echo", nil)(rpc.NewError("busy", "business"))
		admit("echo", nil)(context.DeadlineExceeded)
		admit("echo", nil)(context.Canceled)
		admit("echo", nil)(direct.ErrBusy)
		admit("echo", nil)(discovery.ErrUnavailable)
		admit("echo", nil)(errors.New("local selector failure"))
		admit("echo", nil)(io.ErrUnexpectedEOF)
		stale(nil)
		admit("echo", direct.ErrCircuitOpen)
		admit("other", nil)(nil)
		time.Sleep(time.Second)
		first := admit("echo", nil)
		admit("echo", direct.ErrCircuitOpen)
		first(io.EOF)
		admit("echo", direct.ErrCircuitOpen)
		time.Sleep(time.Second)
		admit("echo", nil)(context.Canceled)
		admit("echo", nil)(nil)
		admit("echo", nil)(nil)
	})
}

func TestAdmissionAndRecovery(t *testing.T) {
	ctx := t.Context()
	started, release := make(chan struct{}), make(chan struct{})
	s := direct.NewMuxServer(direct.WithServerInterceptor(guard.MaxConcurrent(1)))
	err := direct.Register(s, "test", "call", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
		switch *n {
		case 1:
			close(started)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
		case 2:
			panic("private detail")
		}
		return n, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	p, err := direct.DialPool(ctx, s.Addr().String(), direct.WithPoolSize(1), direct.WithClientInterceptor(guard.CircuitBreaker(1, time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	call := func(n int) error { return p.Call(ctx, "test", "call", n, new(int)) }
	done := make(chan error, 1)
	go func() { done <- call(1) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("not admitted")
	}
	if err := call(3); direct.Status(err) != "resource_exhausted" {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := call(2); direct.Status(err) != "internal" {
		t.Fatal(err)
	}
	if err := call(3); !errors.Is(err, direct.ErrCircuitOpen) {
		t.Fatal(err)
	}
	// A second caller can still use the same server after a handler panic.
	q, err := direct.Dial(ctx, s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err := q.Call(ctx, "test", "call", 3, new(int)); err != nil {
		t.Fatal(err)
	}
}
