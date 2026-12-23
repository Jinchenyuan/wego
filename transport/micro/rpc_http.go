package micro

import (
	"bufio"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"

	"go-micro.dev/v5/transport"
)

// go-micro v5.19.1 writes each part of an HTTP/1 response directly to
// the hijacked connection. Keep its HTTP server, framing and timeouts,
// and flush once per Socket.Send for small replies.
func listenRPC(tr transport.Transport, addr string, opts ...transport.ListenOption) (transport.Listener, error) {
	// NetListener bypasses go-micro's TLS setup and port range selection.
	// Only supply it for the built-in plain HTTP transport on a single port.
	_, port, err := net.SplitHostPort(addr)
	if len(opts) != 0 || err != nil || strings.Contains(port, "-") ||
		reflect.TypeOf(tr) != reflect.TypeOf(transport.NewHTTPTransport()) {
		return tr.Listen(addr, opts...)
	}
	cfg := tr.Options()
	if cfg.Secure || cfg.TLSConfig != nil {
		return tr.Listen(addr)
	}
	raw, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	tcp := &rpcTCPListener{Listener: raw, peers: make(map[string][]*rpcHTTPConn)}
	l, err := tr.Listen(addr, transport.NetListener(tcp))
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return &rpcHTTPListener{Listener: l, tcp: tcp}, nil
}

type rpcHTTPListener struct {
	transport.Listener
	tcp *rpcTCPListener
}

func (l *rpcHTTPListener) Accept(serve func(transport.Socket)) error {
	return l.Listener.Accept(func(s transport.Socket) {
		serve(&rpcHTTPSocket{Socket: s, listener: l.tcp})
	})
}

// Socket exposes only the peer address. A wildcard listener can accept
// the same peer on different local IPs. Only batch unambiguous matches.
type rpcTCPListener struct {
	net.Listener
	mu    sync.Mutex
	peers map[string][]*rpcHTTPConn
}

func (l *rpcTCPListener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &rpcHTTPConn{Conn: raw, listener: l}
	key := raw.RemoteAddr().String()
	l.mu.Lock()
	l.peers[key] = append(l.peers[key], c)
	l.mu.Unlock()
	return c, nil
}

func (l *rpcTCPListener) connection(key string) *rpcHTTPConn {
	l.mu.Lock()
	defer l.mu.Unlock()
	if peers := l.peers[key]; len(peers) == 1 {
		return peers[0]
	}
	return nil
}

type rpcHTTPConn struct {
	net.Conn
	listener *rpcTCPListener
	mu       sync.Mutex
	writer   *bufio.Writer
}

func (c *rpcHTTPConn) Close() error {
	l, key := c.listener, c.RemoteAddr().String()
	l.mu.Lock()
	peers := l.peers[key]
	if i := slices.Index(peers, c); i >= 0 {
		if len(peers) == 1 {
			delete(l.peers, key)
		} else {
			l.peers[key] = slices.Delete(peers, i, i+1)
		}
	}
	l.mu.Unlock()
	return c.Conn.Close()
}

func (c *rpcHTTPConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writer != nil {
		return c.writer.Write(b)
	}
	return c.Conn.Write(b)
}

func (c *rpcHTTPConn) flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writer.Flush()
}

type rpcHTTPSocket struct {
	transport.Socket
	listener *rpcTCPListener
	conn     *rpcHTTPConn
	sendMu   sync.Mutex
}

func (s *rpcHTTPSocket) Recv(msg *transport.Message) error {
	if err := s.Socket.Recv(msg); err != nil {
		return err
	}
	// ServeConn reads the first request before starting any senders.
	// Only HTTP/1 has handed off ownership of the connection at this
	// point. recvHTTP2 always sets :path and owns its own flushing.
	if s.listener != nil {
		if _, h2 := msg.Header[":path"]; !h2 {
			if c := s.listener.connection(s.Remote()); c != nil {
				c.mu.Lock()
				c.writer = bufio.NewWriterSize(c.Conn, 1024)
				c.mu.Unlock()
				s.conn = c
			}
		}
		s.listener = nil
	}
	return nil
}

func (s *rpcHTTPSocket) Send(msg *transport.Message) error {
	if s.conn == nil {
		return s.Socket.Send(msg)
	}
	// A connection may have multiple outbound goroutines. Keep each
	// complete response and its flush together, including stream frames.
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	err := s.Socket.Send(msg)
	if err == nil {
		err = s.conn.flush()
	}
	if err != nil {
		// A partial frame cannot be reused for the next call.
		_ = s.conn.Close()
	}
	return err
}

// The native socket protects Send against Close. Extend that protection
// through the final flush before go-micro closes the hijacked connection.
func (s *rpcHTTPSocket) Close() error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.Socket.Close()
}
