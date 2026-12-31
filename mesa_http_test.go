package wego

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestMesaHTTPDrain(t *testing.T) {
	for _, mode := range []string{"complete", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			port := ln.Addr().(*net.TCPAddr).Port
			ln.Close()
			m, err := New(WithHttpPort(port))
			if err != nil {
				t.Fatal(err)
			}
			m.httpServer.Addr = addr
			draining, closed := make(chan struct{}), make(chan struct{})
			entered, release := make(chan struct{}), make(chan struct{})
			canceled := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			m.own(func() error { close(closed); return nil })
			m.httpServer.RegisterOnShutdown(func() { close(draining) })
			m.httpServer.GetEngine().GET("/wait", func(c *gin.Context) {
				close(entered)
				select {
				case <-release:
					c.Status(http.StatusNoContent)
				case <-c.Request.Context().Done():
					close(canceled)
					<-release
				}
			})
			run := runMesa(t, m)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			request := make(chan error, 1)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/wait", nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode != http.StatusNoContent {
						err = errors.New(resp.Status)
					}
				}
				request <- err
			}()
			select {
			case <-entered:
			case err := <-request:
				t.Fatalf("request failed: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			stopCtx := ctx
			var want error
			if mode == "deadline" {
				var expire context.CancelFunc
				stopCtx, expire = context.WithTimeout(ctx, 30*time.Millisecond)
				defer expire()
				want = context.DeadlineExceeded
			}
			result := make(chan error, 1)
			go func() { result <- m.Shutdown(stopCtx) }()
			select {
			case <-draining:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "complete" {
				if m.Readiness(ctx).OK || m.Liveness().OK {
					t.Fatal("reported healthy during drain")
				}
				waitCtx, stop := context.WithTimeout(ctx, 10*time.Millisecond)
				defer stop()
				if err := m.Shutdown(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("waiter: %v", err)
				}
				select {
				case <-closed:
					t.Fatal("released resources during request")
				default:
				}
				unblock()
			}
			select {
			case err := <-result:
				if !errors.Is(err, want) {
					t.Fatalf("Shutdown: got %v, want %v", err, want)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "deadline" {
				select {
				case <-canceled:
				case <-ctx.Done():
					t.Fatal("request survived shutdown deadline")
				}
				select {
				case <-closed:
					t.Fatal("resources released before HTTP handler exited")
				case <-time.After(20 * time.Millisecond):
				}
				if m.State() != StateStopping {
					t.Fatal(m.State())
				}
				unblock()
			}
			select {
			case err := <-run:
				if !errors.Is(err, want) {
					t.Fatalf("Run: got %v, want %v", err, want)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case <-closed:
			default:
				t.Fatal("resource was not closed")
			}
			if err := <-request; mode == "complete" && err != nil {
				t.Fatal(err)
			}
			again, err := net.Listen("tcp4", addr)
			if err != nil {
				t.Fatal(err)
			}
			again.Close()
		})
	}
}
