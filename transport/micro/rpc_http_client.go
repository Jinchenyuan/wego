package micro

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go-micro.dev/v5/transport"
)

// go-micro v5.19.1 uses WithStream for both pooled unary calls and
// streams. Its HTTP client materializes the entire response with ReadAll
// before the codec sees it. Keep framing in net/http and size that read
// from the parsed response on direct HTTP/1 connections.
type rpcClientTransport struct{ transport.Transport }

func rpcOutbound(tr transport.Transport) transport.Transport {
	if reflect.TypeOf(tr) != reflect.TypeOf(transport.NewHTTPTransport()) {
		return tr
	}
	return &rpcClientTransport{tr}
}

func (tr *rpcClientTransport) Dial(addr string, opts ...transport.DialOption) (transport.Client, error) {
	// Match transport/http_proxy.go, which checks the HTTPS proxy even
	// for plain connections. Leave CONNECT and proxy errors to go-micro.
	proxy, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: addr}})
	d := transport.DialOptions{Timeout: transport.DefaultDialTimeout}
	for _, opt := range opts {
		opt(&d)
	}
	if proxy != nil {
		return tr.dialProxy(addr, d)
	}
	cfg := tr.Options()
	if err != nil || cfg.Secure || cfg.TLSConfig != nil || !d.Stream {
		// Preserve the native request queue and apply options only once.
		return tr.Transport.Dial(addr, func(o *transport.DialOptions) { *o = d })
	}
	conn, err := net.DialTimeout("tcp", addr, d.Timeout)
	if err != nil {
		return nil, err
	}
	return &rpcHTTPClient{
		conn: conn, addr: addr, timeout: cfg.Timeout, closeAfter: d.ConnClose,
		reader: bufio.NewReader(conn), writer: rpcRequestWriter{bufio.NewWriter(conn)},
	}, nil
}

// In v5.19.1 proxyDial can overwrite a failed CONNECT error with a
// successful Body.Close and return (nil, nil). The native Dial then
// dereferences the nil connection. Keep this guard local to the built-in
// proxy dial, outside user-provided DialOption callbacks.
func (tr *rpcClientTransport) dialProxy(addr string, d transport.DialOptions) (c transport.Client, err error) {
	defer func() {
		if v := recover(); v != nil {
			e, ok := v.(runtime.Error)
			if !ok {
				panic(v)
			}
			err = fmt.Errorf("go-micro HTTP proxy CONNECT failed: %w", e)
		}
	}()
	return tr.Transport.Dial(addr, func(o *transport.DialOptions) { *o = d })
}

// Expose buffered writes but not ReaderFrom. Otherwise bufio delegates
// large request bodies to TCPConn.ReadFrom, which allocates a second
// copy buffer instead of using net/http's pooled one.
type requestBuffer interface {
	io.Writer
	io.ByteWriter
	io.StringWriter
	Flush() error
}

type rpcRequestWriter struct{ requestBuffer }

type rpcHTTPClient struct {
	conn       net.Conn
	addr       string
	timeout    time.Duration
	closeAfter bool
	sendMu     sync.Mutex
	writer     rpcRequestWriter
	recvMu     sync.Mutex
	reader     *bufio.Reader
	closed     bool
	// Unary Send and Recv use the same deadline. Streams remain duplex.
	requestDeadline atomic.Pointer[time.Time]
}

func (c *rpcHTTPClient) Local() string  { return c.conn.LocalAddr().String() }
func (c *rpcHTTPClient) Remote() string { return c.conn.RemoteAddr().String() }

// Close must unblock a concurrent Send or Recv on cancellation.
func (c *rpcHTTPClient) Close() error {
	err := c.conn.Close()
	c.recvMu.Lock()
	c.closed = true
	c.reader.Reset(nil)
	c.recvMu.Unlock()
	return err
}

func (c *rpcHTTPClient) deadline(budget *time.Time) error {
	if c.timeout > 0 {
		limit := time.Now().Add(c.timeout)
		if budget == nil || limit.Before(*budget) {
			return c.conn.SetDeadline(limit)
		}
	}
	if budget != nil {
		return c.conn.SetDeadline(*budget)
	}
	return nil
}

func (c *rpcHTTPClient) Send(msg *transport.Message) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	var budget *time.Time
	if raw := msg.Header[budgetHeader]; raw != "" && isUnaryRPC(msg.Header) {
		if ns, err := strconv.ParseInt(raw, 10, 64); err == nil && ns > 0 {
			end := time.Now().Add(time.Duration(ns))
			budget = &end
			c.requestDeadline.Store(budget)
		}
	}
	h := make(http.Header, len(msg.Header))
	for k, v := range msg.Header {
		h.Set(k, v)
	}
	req := http.Request{
		Method: http.MethodPost, URL: &url.URL{Scheme: "http", Host: c.addr},
		Host: c.addr, Header: h, Close: c.closeAfter,
		Body: io.NopCloser(bytes.NewReader(msg.Body)), ContentLength: int64(len(msg.Body)),
	}
	if err := c.deadline(budget); err != nil {
		return err
	}
	if err := req.Write(&c.writer); err != nil {
		_ = c.Close()
		return err
	}
	return c.writer.Flush()
}

func (c *rpcHTTPClient) Recv(msg *transport.Message) error {
	if msg == nil {
		return errors.New("message passed in is nil")
	}
	c.recvMu.Lock()
	defer c.recvMu.Unlock()
	if c.closed {
		return io.EOF
	}
	budget := c.requestDeadline.Swap(nil)
	if budget != nil {
		// A short call must not leave a deadline on a pooled connection.
		defer c.conn.SetDeadline(time.Time{})
	}
	if err := c.deadline(budget); err != nil {
		return err
	}
	rsp, err := http.ReadResponse(c.reader, nil)
	if err != nil {
		return err
	}
	body, err := readRPCResponse(rsp)
	closeErr := rsp.Body.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return fmt.Errorf("failed to close body: %w", closeErr)
	}
	if rsp.StatusCode != http.StatusOK {
		return errors.New(rsp.Status + ": " + string(body))
	}
	msg.Body = body
	if msg.Header == nil {
		msg.Header = make(map[string]string, len(rsp.Header))
	}
	for k, vs := range rsp.Header {
		msg.Header[k] = vs[0]
	}
	return nil
}

func readRPCResponse(rsp *http.Response) ([]byte, error) {
	// Bound speculative allocation, not the accepted message size. A
	// chunked or close-delimited response has no known length.
	if rsp.ContentLength <= 0 || rsp.ContentLength > 1<<20 {
		return io.ReadAll(rsp.Body)
	}
	body := make([]byte, rsp.ContentLength)
	_, err := io.ReadFull(rsp.Body, body)
	return body, err
}
