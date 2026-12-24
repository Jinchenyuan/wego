package direct

import (
	"bufio"
	"context"
	"net"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

// One reader per socket owns frame assembly. Handlers run concurrently,
// serializing only the final writes. The reader never waits for a dispatch
// slot, so Cancel can pass a saturated set of handlers.
type muxConn struct {
	s      *Server
	conn   net.Conn
	writes sync.Mutex
	wg     sync.WaitGroup

	mu            sync.Mutex
	active        map[uint64]context.CancelFunc
	readingHeader bool
	ready         []response
	batch         frameBatch
}

func (s *Server) serveMux(base context.Context, c net.Conn) {
	m := &muxConn{s: s, conn: c, active: make(map[uint64]context.CancelFunc)}
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	m.readRequests(ctx)
	s.mu.Lock()
	draining := s.stopping
	s.mu.Unlock()
	if draining && ctx.Err() == nil {
		// Stop interrupted reads. Keep the write side until handlers finish.
		m.writeControl(protocol.GoAway)
	} else {
		cancel()
		c.Close()
	}
	m.wg.Wait()
}

// Serialize deadline changes with Stop, which wakes blocked readers by
// expiring their deadline. No subsequent read may clear that wake-up.
func (m *muxConn) readDeadline(d time.Time) bool {
	m.s.mu.Lock()
	defer m.s.mu.Unlock()
	return !m.s.stopping && m.conn.SetReadDeadline(d) == nil
}

func (m *muxConn) beginHeader() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readingHeader = true
	var until time.Time
	if len(m.active) == 0 {
		until = time.Now().Add(m.s.cfg.idle)
	}
	return m.readDeadline(until)
}

func (m *muxConn) readRequests(ctx context.Context) {
	r := bufio.NewReader(m.conn)
	var last uint64
	for m.beginHeader() {
		b := m.s.buffers.Take(m.conn, m.s.cfg.limits)
		h, err := b.ReadHeaderFrom(r)
		m.mu.Lock()
		m.readingHeader = false
		m.mu.Unlock()
		if err != nil {
			m.s.buffers.Put(b)
			return
		}
		if h.Type == protocol.Request && h.RequestID > last {
			last = h.RequestID
			if !m.readRequest(ctx, r, b, h) {
				return
			}
			continue
		}
		m.s.buffers.Put(b)
		switch h.Type {
		case protocol.Cancel:
			if h.RequestID > last {
				return
			}
			m.mu.Lock()
			cancel := m.active[h.RequestID]
			m.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		case protocol.Ping:
			if m.writeControl(protocol.Pong) != nil {
				return
			}
		default:
			return
		}
	}
}

func (m *muxConn) readRequest(base context.Context, r *bufio.Reader, b *transport.Conn, h protocol.Header) bool {
	timeout := m.s.cfg.request
	if h.Timeout != 0 {
		timeout = min(timeout, time.Duration(h.Timeout)*time.Millisecond)
	}
	until := time.Now().Add(timeout)
	if r.Buffered() < int(h.MetadataLen)+int(h.BodyLen) && !m.readDeadline(until) {
		m.s.buffers.Put(b)
		return false
	}
	f, err := b.ReadPayloadFrom(r, h)
	if err != nil {
		m.s.buffers.Put(b)
		return false
	}
	m.mu.Lock()
	m.s.mu.Lock()
	stopping := m.s.stopping
	admitted := false
	if !stopping && len(m.active) < m.s.cfg.inFlight {
		select {
		case m.s.handlers <- struct{}{}:
			admitted = true
		default:
		}
	}
	m.s.mu.Unlock()
	if !admitted {
		m.mu.Unlock()
		defer m.s.buffers.Put(b)
		if stopping {
			return false
		}
		if prepareResponse(b, h, "resource_exhausted", nil) != nil {
			return false
		}
		m.writes.Lock()
		defer m.writes.Unlock()
		return m.write(b) == nil
	}
	ctx, cancel := context.WithDeadline(base, until)
	m.active[h.RequestID] = cancel
	m.mu.Unlock()
	m.wg.Go(func() {
		code, public := m.s.dispatch(ctx, b, f)
		if ctx.Err() == context.Canceled {
			code, public = "canceled", nil
		}
		cancel()
		if err := prepareResponse(b, h, code, public); err != nil {
			m.conn.Close()
			m.mu.Lock()
			delete(m.active, h.RequestID)
			<-m.s.handlers
			m.mu.Unlock()
			m.s.buffers.Put(b)
			return
		}
		m.respond(response{h.RequestID, b})
	})
	return true
}

type response struct {
	id  uint64
	buf *transport.Conn
}

// The first completed handler writes; concurrent completions join its next
// batch. Queued replies still occupy their admission slots, bounding memory
// even when the peer stops reading. Only the writer returns their buffers.
func (m *muxConn) respond(r response) {
	m.mu.Lock()
	m.ready = append(m.ready, r)
	leader := len(m.ready) == 1
	m.mu.Unlock()
	// The handler that enqueues into an empty queue owns the next
	// write. Keep ownership while a bounded batch leaves work behind.
	for leader {
		m.writes.Lock()
		m.mu.Lock()
		n := 0
		for _, next := range m.ready {
			if m.batch.full(next.buf) {
				break
			}
			m.batch.add(next.buf)
			delete(m.active, next.id)
			<-m.s.handlers
			n++
		}
		clear(m.ready[:n])
		leader = n < len(m.ready)
		if !leader {
			m.ready = m.ready[:0]
		} else {
			m.ready = m.ready[n:]
		}
		if len(m.active) == 0 && m.readingHeader {
			m.readDeadline(time.Now().Add(m.s.cfg.idle))
		}
		m.mu.Unlock()
		if err := m.batch.flush(m.conn, time.Now().Add(m.s.cfg.request), &m.s.buffers); err != nil {
			m.conn.Close()
		}
		m.writes.Unlock()
	}
}

func (m *muxConn) write(b *transport.Conn) error {
	if err := m.conn.SetWriteDeadline(time.Now().Add(m.s.cfg.request)); err != nil {
		return err
	}
	return b.WriteFrame()
}

func (m *muxConn) writeControl(kind protocol.MessageType) error {
	m.writes.Lock()
	defer m.writes.Unlock()
	if err := m.conn.SetWriteDeadline(time.Now().Add(m.s.cfg.request)); err != nil {
		return err
	}
	return protocol.WriteFrame(m.conn, protocol.Frame{Header: control(kind, 0)}, m.s.cfg.limits)
}
