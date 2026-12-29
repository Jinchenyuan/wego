package direct

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func TestAdaptiveWireSamples(t *testing.T) {
	for _, detect := range []bool{false, true} {
		t.Run(fmt.Sprint(detect), func(t *testing.T) {
			var reg discovery.Memory
			s := NewMuxServer(WithRegistry(&reg))
			entered := make(chan struct{})
			must(t, Register(s, "svc", "wait", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
				if *n == 0 {
					close(entered)
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}))
			must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
			must(t, Register(s, "svc", "app", codec.Raw, func(ctx context.Context, _ *[]byte) (*[]byte, error) {
				return nil, rpc.NewError("business", "rejected")
			}))
			must(t, s.Start(t.Context(), loopback))
			defer s.Stop(context.Background())
			opts := []Option{WithSelector(selector.Adaptive(selector.WithDecay(time.Second))), WithPoolSize(1), WithMaxInFlight(1)}
			if detect {
				opts = append(opts, WithOutlierDetection())
			}
			c := serviceClient(t, &reg, opts...)
			value := func(name string) time.Duration {
				snapshot, err := c.HealthSnapshot(t.Context(), "svc", name)
				must(t, err)
				return snapshot[0].PeakEWMA
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.Call(ctx, "svc", "wait", 0, new(int)) }()
			waitFor(t, entered)
			if err := c.Call(t.Context(), "svc", "echo", 1, new(int), rpc.WithTimeout(10*time.Millisecond)); err != context.DeadlineExceeded {
				t.Fatal(err)
			}
			cancel()
			if err := waitFor(t, done); err != context.Canceled {
				t.Fatal(err)
			}
			if err := c.Call(t.Context(), "svc", "echo", brokenJSON{}, new(int)); err == nil {
				t.Fatal("missing encoder failure")
			}
			if err := c.Call(t.Context(), "svc", "echo", 1, new(string)); err == nil {
				t.Fatal("missing decoder failure")
			}
			if value("wait") != 0 || value("echo") != 0 {
				t.Fatal("local error or cancellation polluted RTT")
			}
			must(t, c.Call(t.Context(), "svc", "echo", 1, new(int)))
			var app *rpc.Error
			if err := c.Call(t.Context(), "svc", "app", []byte("a"), new([]byte), rpc.WithCodec(codec.Raw)); !errors.As(err, &app) {
				t.Fatal(err)
			}
			if err := c.Call(t.Context(), "svc", "wait", 1, new(int), rpc.WithTimeout(40*time.Millisecond)); Status(err) != "deadline_exceeded" {
				t.Fatal(err)
			}
			if value("app") <= 0 || value("echo") <= 0 || value("wait") <= 0 {
				t.Fatal("missing feedback")
			}
		})
	}
}

func BenchmarkTwoChoices(b *testing.B) {
	for _, tc := range []struct {
		name   string
		policy selector.Selector
	}{
		{"P2C", selector.P2C()}, {"Adaptive", selector.Adaptive()},
	} {
		for _, count := range []int{2, 8, 32, 128} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, count), func(b *testing.B) {
				c, err := NewServiceClient(&discovery.Memory{}, WithSelector(tc.policy))
				must(b, err)
				defer c.Close()
				s := c.newService()
				items := make([]discovery.Instance, count)
				for i := range items {
					items[i] = discovery.Instance{ID: fmt.Sprint(i), Service: "svc", Address: "localhost:1234"}
				}
				c.update("svc", s, items)
				for i := range items {
					r := c.reserve(s, s.routes.Target(i), "m")
					r.RTT = time.Millisecond
					c.release(s, r, routing.Reached)
				}
				ctx := b.Context()
				b.ReportAllocs()
				for b.Loop() {
					r, err := c.pick(ctx, "m", s)
					if err != nil {
						b.Fatal(err)
					}
					r.RTT = time.Millisecond
					c.release(s, r, routing.Reached)
				}
			})
		}
	}
}
