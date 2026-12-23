package micro

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go-micro.dev/v5/transport"
)

type countWritesListener struct {
	net.Listener
	writes atomic.Int64
}

type countWritesConn struct {
	net.Conn
	writes *atomic.Int64
}

func (l *countWritesListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &countWritesConn{c, &l.writes}, nil
}

func (c *countWritesConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

func serveTestHTTP(t *testing.T, serve func(transport.Socket)) (*rpcHTTPListener, *countWritesListener) {
	t.Helper()
	l, err := listenRPC(transport.NewHTTPTransport(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpListener := l.(*rpcHTTPListener)
	counter := &countWritesListener{Listener: httpListener.tcp.Listener}
	httpListener.tcp.Listener = counter
	done := make(chan error, 1)
	go func() { done <- l.Accept(serve) }()
	t.Cleanup(func() {
		_ = l.Close()
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept: %v", err)
		}
	})
	return httpListener, counter
}

func TestRPCHTTPWrites(t *testing.T) {
	const replies = 20
	served := make(chan struct{})
	l, counter := serveTestHTTP(t, func(s transport.Socket) {
		defer close(served)
		var req transport.Message
		if err := s.Recv(&req); err != nil {
			t.Error(err)
			return
		}
		var wg sync.WaitGroup
		for i := range replies {
			wg.Go(func() {
				body := strconv.Itoa(i)
				if err := s.Send(&transport.Message{Header: map[string]string{"Reply": body}, Body: []byte(body)}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		// Also exercise a frame that spans multiple buffer lengths.
		if err := s.Send(&transport.Message{Body: []byte(strings.Repeat("x", 8192))}); err != nil {
			t.Error(err)
		}
		_ = s.Close()
	})
	c, err := net.DialTimeout("tcp", l.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 0\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(c)
	seen := make(map[string]bool)
	for i := range replies + 1 {
		rsp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rsp.Body)
		_ = rsp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if i == replies {
			if string(b) != strings.Repeat("x", 8192) {
				t.Fatal("corrupt large frame")
			}
		} else if id := rsp.Header.Get("Reply"); id == "" || string(b) != id || seen[id] {
			t.Fatalf("corrupt or duplicate reply %q: %q", id, b)
		} else {
			seen[id] = true
		}
	}
	<-served
	if writes := counter.writes.Load(); writes > replies+3 {
		t.Fatalf("%d writes for %d small replies and one large reply", writes, replies)
	}
}

func TestRPCHTTP2Bypass(t *testing.T) {
	l, _ := serveTestHTTP(t, func(s transport.Socket) {
		var msg transport.Message
		if err := s.Recv(&msg); err != nil {
			t.Error(err)
			return
		}
		if msg.Header[":path"] != "/echo" || s.(*rpcHTTPSocket).conn != nil {
			t.Error("expected native HTTP/2 flushing")
		}
		if err := s.Send(&transport.Message{Body: msg.Body}); err != nil {
			t.Error(err)
		}
		_ = s.Close()
	})
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	c := &http.Client{Transport: &http.Transport{Protocols: protocols}, Timeout: 5 * time.Second}
	defer c.CloseIdleConnections()
	rsp, err := c.Post("http://"+l.Addr()+"/echo", "text/plain", strings.NewReader("echo"))
	if err != nil {
		t.Fatal(err)
	}
	defer rsp.Body.Close()
	b, err := io.ReadAll(rsp.Body)
	if err != nil || rsp.ProtoMajor != 2 || string(b) != "echo" {
		t.Fatalf("HTTP/2 echo: %s %q %v", rsp.Proto, b, err)
	}
}

func TestRPCHTTPListenerFallback(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	tr := transport.NewHTTPTransport()
	l, err := listenRPC(tr, "127.0.0.1:0", transport.NetListener(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.Addr() != raw.Addr().String() {
		t.Fatal("ignored supplied listener")
	}
	// A custom transport can also report "http". Leave Listen to it.
	custom := struct{ transport.Transport }{tr}
	for _, tc := range []struct {
		tr   transport.Transport
		addr string
	}{
		{custom, "127.0.0.1:0"},
		{tr, "127.0.0.1:0-0"},
	} {
		fallback, err := listenRPC(tc.tr, tc.addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = fallback.Close()
		if _, wrapped := fallback.(*rpcHTTPListener); wrapped {
			t.Errorf("unexpected buffering for %T on %s", tc.tr, tc.addr)
		}
	}
	// TLS must still validate the supplied configuration during Listen.
	tr = transport.NewHTTPTransport(transport.TLSConfig(&tls.Config{}))
	if l, err := listenRPC(tr, "127.0.0.1:0"); err == nil {
		l.Close()
		t.Fatal("bypassed TLS setup")
	}
}

// net.Pipe connections share the same remote address, like two connections
// from one peer to different local addresses on a wildcard listener.
type pipeListener struct {
	net.Listener
	peer net.Conn
}

func (l *pipeListener) Accept() (net.Conn, error) {
	c, peer := net.Pipe()
	l.peer = peer
	return c, nil
}

type pipeSocket struct {
	transport.Socket
	netConn net.Conn
}

func (s pipeSocket) Remote() string                { return s.netConn.RemoteAddr().String() }
func (s pipeSocket) Recv(*transport.Message) error { return nil }
func (s pipeSocket) Send(msg *transport.Message) error {
	_, err := s.netConn.Write(msg.Body)
	return err
}

func TestRPCHTTPFlushFailure(t *testing.T) {
	pipes := new(pipeListener)
	l := &rpcTCPListener{Listener: pipes, peers: make(map[string][]*rpcHTTPConn)}
	first, _ := l.Accept()
	defer pipes.peer.Close()
	second, _ := l.Accept()
	key := first.RemoteAddr().String()
	if l.connection(key) != nil {
		t.Fatal("matched an ambiguous peer")
	}
	_ = first.Close()
	_ = first.Close()
	if l.connection(key) != second {
		t.Fatal("lost remaining connection")
	}
	s := &rpcHTTPSocket{Socket: pipeSocket{netConn: second}, listener: l}
	if err := s.Recv(&transport.Message{}); err != nil {
		t.Fatal(err)
	}
	_ = pipes.peer.Close()
	if err := s.Send(&transport.Message{Body: []byte("reply")}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("flush: %v", err)
	}
	if len(l.peers) != 0 {
		t.Fatal("retained failed connection")
	}
}
