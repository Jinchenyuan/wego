package tcp

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func benchmarkEcho(b *testing.B) string {
	ctx, cancel := context.WithCancel(b.Context())
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithHandler(func(_ context.Context, c net.Conn) {
		var buf [128]byte
		for {
			if _, err := io.ReadFull(c, buf[:]); err != nil {
				return
			}
			if _, err := c.Write(buf[:]); err != nil {
				return
			}
		}
	}))
	if err := s.Start(ctx); err != nil {
		cancel()
		b.Fatal(err)
	}
	b.Cleanup(func() { cancel(); _ = s.Stop(context.Background()) })
	return s.Addr().String()
}

func roundTrip(c net.Conn, buf []byte) error {
	if _, err := c.Write(buf); err != nil {
		return err
	}
	_, err := io.ReadFull(c, buf)
	return err
}

func BenchmarkTCPRoundTrip(b *testing.B) {
	addr := benchmarkEcho(b)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			b.Error(err)
			return
		}
		defer c.Close()
		buf := make([]byte, 128)
		for pb.Next() {
			if err := roundTrip(c, buf); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkTCPConnect(b *testing.B) {
	addr := benchmarkEcho(b)
	buf := make([]byte, 128)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			b.Fatal(err)
		}
		err = roundTrip(c, buf)
		c.Close()
		if err != nil {
			b.Fatal(err)
		}
	}
}
