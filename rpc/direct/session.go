package direct

import (
	"bufio"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

// The writer owns out after submit. Neither I/O loop receives a caller's
// request or response object. Only the waiting goroutine decodes a reply.
type request struct {
	started time.Time // set by the writer only for adaptive selection
	ctx     context.Context
	until   time.Time
	flags   uint16
	out     *transport.Conn
	reply   chan result
	id      uint64 // assigned in wire order under pool.mu
}

var requests = sync.Pool{New: func() any { return &request{reply: make(chan result, 1)} }}

func (q *request) recycle() {
	*q = request{reply: q.reply}
	requests.Put(q)
}

type result struct {
	rtt             time.Duration
	responseTimeout bool
	frame           protocol.Frame
	buf             *transport.Conn
	err             error
}

type session struct {
	written  atomic.Uint64 // last request ID in a fully written batch
	pool     *Pool
	conn     net.Conn
	queue    chan *request
	controls chan protocol.Header
	done     chan struct{}

	// Protected by pool.mu.
	load                        int
	draining                    bool
	cause                       error
	last                        uint64
	pending                     map[uint64]*request
	idleSince, lastRead, pingAt time.Time
}

func newSession(p *Pool, c net.Conn) *session {
	now := time.Now()
	return &session{pool: p, conn: c, queue: make(chan *request, p.cfg.inFlight),
		controls: make(chan protocol.Header, p.cfg.inFlight+1), done: make(chan struct{}),
		pending: make(map[uint64]*request), idleSince: now, lastRead: now}
}

func (s *session) stopLocked(err error) func() {
	if s.cause != nil {
		return nil
	}
	var publish func()
	s.cause = err
	if notify := s.pool.onFailure; notify != nil && err != ErrClosed && err != ErrDraining && !s.draining {
		publish = notify(err)
	}
	delete(s.pool.sessions, s)
	clear(s.pending)
	close(s.done)
	s.pool.signalLocked()
	return publish
}

func (s *session) fail(err error) {
	s.pool.mu.Lock()
	publish := s.stopLocked(err)
	s.pool.mu.Unlock()
	s.conn.Close()
	if publish != nil {
		publish()
	}
}

func (s *session) submit(q *request) error {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	if err := q.ctx.Err(); err != nil {
		return err
	}
	if s.cause != nil {
		return s.cause
	}
	if s.draining {
		return ErrDraining
	}
	select {
	case s.queue <- q:
		return nil
	default:
		return ErrBusy // canceled requests may still be queued
	}
}

func (s *session) wait(q *request) result {
	select {
	case r := <-q.reply:
		return r
	case <-s.done:
	case <-q.ctx.Done():
	}
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	// A complete reply can precede an immediate EOF. A published buffer
	// must always be collected, even if the caller has since timed out.
	select {
	case r := <-q.reply:
		return r
	default:
	}
	if err := q.ctx.Err(); err != nil {
		if s.pending[q.id] == q {
			delete(s.pending, q.id)
			// Cancellation is best effort. Never wait for the socket here;
			// the transmitted deadline also bounds remote work.
			select {
			case s.controls <- control(protocol.Cancel, q.id):
			default:
			}
		}
		r := result{err: err, responseTimeout: err == context.DeadlineExceeded && q.id != 0 && q.id <= s.written.Load()}
		if r.responseTimeout && s.pool.cfg.measureRTT {
			r.rtt = q.until.Sub(q.started)
		}
		return r
	}
	return result{err: s.cause}
}

func control(kind protocol.MessageType, id uint64) protocol.Header {
	return protocol.Header{Magic: protocol.Magic, Version: protocol.Version, Type: kind, RequestID: id}
}

func (s *session) prepareLocked(q *request) bool {
	p := s.pool

	if s.cause != nil || q.ctx.Err() != nil {
		return false
	}
	if s.draining || s.last == ^uint64(0) {
		s.draining = true
		p.signalLocked()
		q.reply <- result{err: ErrDraining}
		return false
	}
	var remaining time.Duration
	if p.cfg.measureRTT {
		q.started = time.Now()
		remaining = q.until.Sub(q.started)
	} else {
		remaining = time.Until(q.until)
	}
	budget, err := protocol.TimeoutMillis(remaining)
	if err != nil {
		q.reply <- result{err: err}
		return false
	}
	q.id = s.last + 1
	h := control(protocol.Request, q.id)
	h.Flags, h.Timeout = q.flags, budget
	if err := q.out.Seal(h); err != nil {
		q.reply <- result{err: err}
		return false
	}
	s.last = q.id
	s.pending[q.id] = q
	if s.last == ^uint64(0) {
		s.draining = true
		p.signalLocked()
	}

	return true
}

// Only the writer advances last. The pending map can already contain a
// request whose batch is blocked in Write, so publish progress after flush.
func (s *session) flushRequests(batch *frameBatch, deadline time.Time) error {
	if err := batch.flush(s.conn, deadline, &s.pool.buffers); err != nil {
		return err
	}
	if s.pool.onFailure != nil || s.pool.cfg.measureRTT {
		s.written.Store(s.last)
	}
	return nil
}

// Drain only frames already waiting. Never wait to fill a batch or let a
// large frame or a short deadline hold unrelated small calls behind it.
func (s *session) writeRequests(q *request, batch *frameBatch) error {
	p := s.pool
	var deadline time.Time
	// Snapshot the upper bound so canceled requests can't starve control
	// frames. This goroutine is the queue's only consumer.
	left := min(len(s.queue), len(batch.frames)-1)
	for {
		// Once the ID is published the reader can deliver a reply and
		// the caller can recycle q. Only the frame stays writer-owned.
		out, until := q.out, q.until
		urgent := time.Until(until) < time.Millisecond
		if batch.full(out) || urgent {
			if err := s.flushRequests(batch, deadline); err != nil {
				p.buffers.Put(out)
				return err
			}
		}
		p.mu.Lock()
		send := s.prepareLocked(q)
		p.mu.Unlock()
		if send {
			if batch.n == 0 || until.Before(deadline) {
				deadline = until
			}
			batch.add(out)
		} else {
			p.buffers.Put(out)
		}
		if left == 0 || batch.bytes >= batchBytes || urgent || len(s.controls) > 0 {
			return s.flushRequests(batch, deadline)
		}
		left--
		q = <-s.queue
	}
}

func (s *session) writeControl(h protocol.Header) error {
	cfg := s.pool.cfg
	if err := s.conn.SetWriteDeadline(time.Now().Add(min(cfg.request, cfg.pongTimeout))); err != nil {
		return err
	}
	return protocol.WriteFrame(s.conn, protocol.Frame{Header: h}, cfg.limits)
}

func (s *session) maintain(now time.Time) error {
	p := s.pool
	p.mu.Lock()
	if s.load == 0 && now.Sub(s.idleSince) >= p.cfg.idle {
		s.draining = true
		p.mu.Unlock()
		return ErrClosed
	}
	if !s.pingAt.IsZero() && now.Sub(s.pingAt) >= p.cfg.pongTimeout {
		p.stats.HeartbeatTimeouts++
		p.mu.Unlock()
		return ErrHeartbeat
	}
	ping := p.cfg.heartbeat > 0 && !s.draining && s.pingAt.IsZero() && now.Sub(s.lastRead) >= p.cfg.heartbeat
	if ping {
		s.pingAt = now
	}
	p.mu.Unlock()
	if ping {
		return s.writeControl(control(protocol.Ping, 0))
	}
	return nil
}

func (s *session) writeLoop() {
	var batch frameBatch
	cfg := s.pool.cfg
	period := cfg.idle
	if cfg.heartbeat > 0 {
		period = min(period, cfg.heartbeat, cfg.pongTimeout)
	}
	tick := time.NewTicker(max(time.Millisecond, period/2))
	defer tick.Stop()
	defer func() {
		// submit cannot enqueue after stopLocked. Release frames that never
		// reached the socket without touching caller-owned objects.
		for len(s.queue) > 0 {
			s.pool.buffers.Put((<-s.queue).out)
		}
	}()
	for {
		var err error
		select {
		case <-s.done:
			return
		case h := <-s.controls:
			err = s.writeControl(h)
		case now := <-tick.C:
			err = s.maintain(now)
		case q := <-s.queue:
			err = s.writeRequests(q, &batch)
		}
		if err != nil {
			s.fail(err)
			return
		}
	}
}

func (s *session) readLoop() {
	r := bufio.NewReader(s.conn)
	p := s.pool
	for {
		buf := p.buffers.Take(s.conn, p.cfg.limits)
		h, err := buf.ReadHeaderFrom(r)
		var f protocol.Frame
		if err == nil && h.Type == protocol.Response {
			if r.Buffered() >= int(h.MetadataLen)+int(h.BodyLen) {
				f, err = buf.ReadPayloadFrom(r, h)
			} else {
				// A partial payload must not pin this connection forever.
				if err = s.conn.SetReadDeadline(time.Now().Add(p.cfg.request)); err == nil {
					f, err = buf.ReadPayloadFrom(r, h)
				}
				if err == nil {
					err = s.conn.SetReadDeadline(time.Time{})
				}
			}
		}
		if err == nil {
			var delivered bool
			delivered, err = s.receive(h, f, buf)
			if delivered {
				continue
			}
		}
		p.buffers.Put(buf)
		if err != nil {
			s.fail(err)
			return
		}
	}
}

// receive transfers ownership only for a matching live request. IDs never
// wrap, so retired IDs can be ignored without an unbounded tombstone map.
func (s *session) receive(h protocol.Header, f protocol.Frame, buf *transport.Conn) (bool, error) {
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.cause != nil {
		return false, s.cause
	}
	s.lastRead = time.Now()
	switch h.Type {
	case protocol.Response:
		if h.RequestID > s.last {
			return false, ErrResponse
		}
		q := s.pending[h.RequestID]
		if q == nil {
			p.stats.LateResponses++
			return false, nil
		}
		if h.Flags&protocol.CodecMask != q.flags {
			return false, ErrResponse
		}
		delete(s.pending, q.id)
		// Receipt proves the request reached the peer even if the writer
		// has not published its water mark yet. Sample at handoff so a
		// descheduled caller cannot turn a timely reply into a timeout.
		late := (p.onFailure != nil || p.cfg.measureRTT) && !s.lastRead.Before(q.until)
		reply := result{frame: f, buf: buf, responseTimeout: late}
		if p.cfg.measureRTT {
			reply.rtt = s.lastRead.Sub(q.started)
		}
		q.reply <- reply
		return true, nil
	case protocol.Pong:
		s.pingAt = time.Time{}
	case protocol.GoAway:
		s.pingAt = time.Time{}
		s.draining = true
		p.signalLocked()
		if s.load == 0 {
			return false, ErrDraining
		}
	default:
		return false, ErrResponse
	}
	return false, nil
}
