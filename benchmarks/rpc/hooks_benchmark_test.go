package rpcbench

import (
	"context"
	"testing"

	rpcexample "github.com/Jinchenyuan/wego/examples/rpc"
	"github.com/Jinchenyuan/wego/internal/rpctest/echo"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/observe"
	"github.com/Jinchenyuan/wego/telemetry"
)

// BenchmarkUnaryHooks compares the same generated Ping over one multiplexed
// loopback connection. Metrics run on both sides with a warm registry.
func BenchmarkUnaryHooks(b *testing.B) {
	for _, mode := range []string{"disabled", "metrics"} {
		b.Run(mode, func(b *testing.B) {
			var hooks []rpc.Interceptor
			if mode == "metrics" {
				hooks = []rpc.Interceptor{observe.Metrics(telemetry.NewRegistry())}
			}
			s := direct.NewMuxServer(direct.WithServerInterceptor(hooks...))
			if err := rpcexample.RegisterEchoRPC(s, echo.Service{}); err != nil {
				b.Fatal(err)
			}
			if err := s.Start(b.Context(), "127.0.0.1:0"); err != nil {
				b.Fatal(err)
			}
			defer s.Stop(context.Background())
			p, err := direct.DialPool(b.Context(), s.Addr().String(), direct.WithPoolSize(1), direct.WithClientInterceptor(hooks...))
			if err != nil {
				b.Fatal(err)
			}
			defer p.Close()
			e, err := rpcexample.NewEchoRPC(p)
			if err != nil {
				b.Fatal(err)
			}
			if err := e.Ping(b.Context()); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := e.Ping(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
