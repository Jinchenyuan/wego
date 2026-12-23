package micro

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"go-micro.dev/v5/transport"
)

func TestRPCHTTPClientFraming(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\n"
	const fixed = ok + "Content-Length: 3\r\nX-Item: one\r\nX-Item: two\r\n\r\nabc"
	const chunked = ok + "Transfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n2\r\nde\r\n1\r\nf\r\n0\r\nX-End: yes\r\n\r\n"
	const failure = "HTTP/1.1 503 Busy\r\nContent-Length: 5\r\n\r\nlater"
	wire := fixed + chunked + failure + ok + "Content-Length: 0\r\n\r\n" + ok + "Connection: close\r\n\r\nlast"
	c := &rpcHTTPClient{reader: bufio.NewReader(strings.NewReader(wire))}
	if err := c.Recv(nil); err == nil {
		t.Fatal("accepted nil destination")
	}
	first := transport.Message{Header: map[string]string{"Keep": "existing"}}
	if err := c.Recv(&first); err != nil || first.Header["X-Item"] != "one" || first.Header["Keep"] != "existing" {
		t.Fatalf("first frame: %v, %v", first, err)
	}
	var msg transport.Message
	if err := c.Recv(&msg); err != nil || string(msg.Body) != "def" {
		t.Fatalf("chunked: %q, %v", msg.Body, err)
	}
	if err := c.Recv(&msg); err == nil || err.Error() != "503 Busy: later" || string(msg.Body) != "def" {
		t.Fatalf("failed response changed destination: %q, %v", msg.Body, err)
	}
	if err := c.Recv(&msg); err != nil || len(msg.Body) != 0 {
		t.Fatalf("empty: %q, %v", msg.Body, err)
	}
	if err := c.Recv(&msg); err != nil || string(msg.Body) != "last" || string(first.Body) != "abc" {
		t.Fatalf("close-delimited: %q, previous %q, %v", msg.Body, first.Body, err)
	}
	for _, bad := range []string{
		"Content-Length: 5\r\n\r\nabc",
		"Content-Length: 9223372036854775807\r\n\r\nabc",
		"Content-Length: 3\r\nContent-Length: 5\r\n\r\nabc",
		"Transfer-Encoding: chunked\r\n\r\n3\r\nab",
	} {
		c.reader.Reset(strings.NewReader(ok + bad))
		if err := c.Recv(&msg); err == nil || string(msg.Body) != "last" {
			t.Fatalf("accepted malformed frame %q or copied partial data", bad)
		}
	}
}

func TestRPCHTTPClientRoundTrip(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" || !r.Close || r.Header.Get("X-Probe") != "echo" {
			t.Errorf("unexpected request: %s %s %v %v", r.Method, r.URL, r.Close, r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}))
	defer server.Close()
	tr := rpcOutbound(transport.NewHTTPTransport(transport.Timeout(5 * time.Second)))
	for _, size := range []int{0, 1, 64 << 10, 1 << 20, 1<<20 + 1} {
		c, err := tr.Dial(server.Listener.Addr().String(), transport.WithStream(), transport.WithConnClose())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := c.(*rpcHTTPClient); !ok || c.Local() == "" || c.Remote() != server.Listener.Addr().String() {
			t.Fatalf("unexpected connection %T %s -> %s", c, c.Local(), c.Remote())
		}
		req := transport.Message{Header: map[string]string{"X-Probe": "echo"}, Body: bytes.Repeat([]byte("w"), size)}
		if err := c.Send(&req); err != nil {
			_ = c.Close()
			t.Fatal(err)
		}
		var rsp transport.Message
		err = c.Recv(&rsp)
		_ = c.Close()
		if err != nil || !bytes.Equal(req.Body, rsp.Body) {
			t.Fatalf("size %d: got %d bytes, %v", size, len(rsp.Body), err)
		}
	}
}

func TestRPCHTTPClientFallback(t *testing.T) {
	custom := struct{ transport.Transport }{transport.NewHTTPTransport()}
	if rpcOutbound(custom) != custom {
		t.Fatal("replaced custom transport")
	}
	tr := rpcOutbound(transport.NewHTTPTransport())
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	applied := 0
	c, err := tr.Dial(plain.Listener.Addr().String(), func(d *transport.DialOptions) { applied++ })
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if _, wrapped := c.(*rpcHTTPClient); wrapped || applied != 1 {
		t.Fatalf("non-stream dial used %T, applied options %d times", c, applied)
	}

	secure := httptest.NewTLSServer(http.NotFoundHandler())
	defer secure.Close()
	cfg := secure.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	if err := tr.Init(transport.TLSConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	c, err = tr.Dial(secure.Listener.Addr().String(), transport.WithStream())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if _, wrapped := c.(*rpcHTTPClient); wrapped {
		t.Fatal("bypassed TLS")
	}
}

func TestRPCHTTPClientReadInterrupted(t *testing.T) {
	for _, timeout := range []time.Duration{0, 10 * time.Millisecond} {
		conn, peer := net.Pipe()
		c := &rpcHTTPClient{conn: conn, reader: bufio.NewReader(conn), timeout: timeout}
		done := make(chan error, 1)
		go func() { done <- c.Recv(new(transport.Message)) }()
		if timeout == 0 {
			// Synchronize with the reader, then leave the frame incomplete.
			if _, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nx"); err != nil {
				t.Fatal(err)
			}
			_ = c.Close()
		}
		select {
		case err := <-done:
			var ne net.Error
			if err == nil || timeout > 0 && (!errors.As(err, &ne) || !ne.Timeout()) {
				t.Fatalf("timeout %s: %v", timeout, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Recv blocked")
		}
		_ = peer.Close()
		_ = c.Close()
	}
}

// ProxyFromEnvironment caches its first lookup. Isolate the environment
// from both the developer's proxy and other tests in this process.
func TestRPCHTTPClientProxy(t *testing.T) {
	const target = "orders.invalid:8080"
	if os.Getenv("WEGO_TEST_PROXY_CHILD") == "1" {
		tr := rpcOutbound(transport.NewHTTPTransport())
		c, err := tr.Dial(target, transport.WithStream(), transport.WithTimeout(2*time.Second))
		if err == nil {
			_ = c.Close()
			t.Fatal("ignored proxy rejection")
		}
		if !strings.Contains(err.Error(), "proxy CONNECT failed") && !strings.Contains(err.Error(), "403 Forbidden") {
			t.Fatal(err)
		}
		c, err = tr.Dial("allowed.invalid:8080", transport.WithStream(), transport.WithTimeout(2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
		if _, wrapped := c.(*rpcHTTPClient); wrapped {
			t.Fatal("bypassed proxy")
		}
		return
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if r.Host == "allowed.invalid:8080" {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Host != target {
			t.Errorf("unexpected target: %s", r.Host)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRPCHTTPClientProxy$")
	cmd.Env = append(os.Environ(), "WEGO_TEST_PROXY_CHILD=1", "HTTPS_PROXY="+proxy.URL,
		"NO_PROXY=", "no_proxy=", "GORACE=atexit_sleep_ms=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("proxy dial: %v\n%s", err, out)
	}
}

func TestRPCHTTPClientCloseDiscardsReadAhead(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	const frame = "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nx"
	c := &rpcHTTPClient{conn: conn, reader: bufio.NewReader(strings.NewReader(frame + frame))}
	var msg transport.Message
	if err := c.Recv(&msg); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Recv(&msg); !errors.Is(err, io.EOF) {
		t.Fatalf("read after close: %v", err)
	}
}
