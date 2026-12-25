package direct

import (
	"container/list"
	"context"
	"net"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

var _ rpc.Client = (*Pool)(nil)

// Pool multiplexes calls to one address. A new call may dial a replacement
// connection. An exchange is never moved or replayed after submission.
type Pool struct {
	onFailure func(error) func() // optional, installed before the first dial
	address   string
	cfg       config
	buffers   transport.Buffers
	workers   sync.WaitGroup

	// One lock protects slot reservations, membership and response handoff.
	// Never hold it over a dial, network I/O, codec or application callback.
	mu       sync.Mutex
	sessions map[*session]struct{}
	closed   bool
	dialing  context.CancelFunc
	delay    time.Duration
	nextDial time.Time
	waiters  list.List // chan *session, oldest first
	stats    PoolStats
}

// PoolStats is a point-in-time snapshot. Dials counts successful connections.
type PoolStats struct {
	Open, InFlight, Waiting                             int
	Dials, DialErrors, LateResponses, HeartbeatTimeouts uint64
}

func (p *Pool) Stats() PoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	stats := p.stats
	stats.Open = len(p.sessions)
	stats.Waiting = p.waiters.Len()
	return stats
}

// A discovered node needs a pool only when its first call is assigned.
func newPool(address string, cfg config) *Pool {
	return &Pool{address: address, cfg: cfg, sessions: make(map[*session]struct{})}
}

// DialPool establishes the first connection to a multiplexed server.
func DialPool(ctx context.Context, address string, opts ...Option) (*Pool, error) {
	p := newPool(address, configure(opts))
	p.mu.Lock()
	_, err := p.dialLocked(ctx)
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return p, nil
}

// dialLocked temporarily drops mu. Only one goroutine may dial per pool.
func (p *Pool) dialLocked(ctx context.Context) (*session, error) {
	dialCtx, cancel := context.WithTimeout(ctx, p.cfg.dial)
	p.dialing = cancel
	p.workers.Add(1)
	defer p.workers.Done()
	p.mu.Unlock()
	d := net.Dialer{KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(dialCtx, "tcp", p.address)
	cancel()
	p.mu.Lock()
	p.dialing = nil
	p.signalLocked()
	if p.closed {
		if conn != nil {
			conn.Close()
		}
		return nil, ErrClosed
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		p.stats.DialErrors++
		p.delay = min(time.Second, max(10*time.Millisecond, 2*p.delay))
		p.nextDial = time.Now().Add(p.delay)
		return nil, err
	}
	p.stats.Dials++
	p.delay = 0
	p.nextDial = time.Time{}
	s := newSession(p, conn)
	p.sessions[s] = struct{}{}
	p.workers.Go(s.readLoop)
	p.workers.Go(s.writeLoop)
	return s, nil
}

// Each notification has exactly one sender under p.mu. A nil session
// means reselect. Only the waiter returns its drained channel to the pool.
var slotSignals = sync.Pool{New: func() any { return make(chan *session, 1) }}

// Membership changes require a new selection (or a retry of the dial).
// Ordinary completions instead transfer their reservation to one waiter.
func (p *Pool) signalLocked() {
	for e := p.waiters.Front(); e != nil; e = p.waiters.Front() {
		p.waiters.Remove(e).(chan *session) <- nil
	}
}

func (p *Pool) acquire(ctx context.Context) (*session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if p.closed {
			return nil, ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var best *session
		var accepting bool
		for s := range p.sessions {
			if s.draining {
				continue
			}
			accepting = true
			if s.load < p.cfg.inFlight && (best == nil || s.load < best.load) {
				best = s
			}
		}
		var delay time.Duration
		if (best == nil || best.load > 0) && len(p.sessions) < p.cfg.poolSize && p.dialing == nil {
			delay = time.Until(p.nextDial)
			if delay <= 0 {
				s, err := p.dialLocked(ctx)
				if err != nil {
					// A failed expansion need not discard a usable connection.
					// No application frame has been submitted at this point.
					if best != nil && best.cause == nil && !best.draining && best.load < p.cfg.inFlight && ctx.Err() == nil {
						continue
					}
					return nil, err
				}
				best = s
			}
		}
		if best != nil {
			best.load++
			p.stats.InFlight++
			return best, nil
		}
		if !accepting && len(p.sessions) == p.cfg.poolSize {
			return nil, ErrDraining
		}
		if p.waiters.Len() >= p.cfg.waiters {
			return nil, ErrBusy
		}
		if slot := p.waitLocked(ctx, delay); slot != nil {
			return slot, nil
		}
	}
}

func (p *Pool) waitLocked(ctx context.Context, delay time.Duration) *session {
	ready := slotSignals.Get().(chan *session)
	elem := p.waiters.PushBack(ready)
	p.mu.Unlock()
	var retry <-chan time.Time
	if delay > 0 {
		retry = time.After(delay)
	}
	var slot *session
	select {
	case <-ctx.Done():
	case slot = <-ready:
	case <-retry:
	}
	p.mu.Lock()
	p.waiters.Remove(elem)
	// A handoff can win the lock after cancellation or a retry woke us.
	// Take that reservation too, so the caller's deferred release runs.
	select {
	case slot = <-ready:
	default:
	}
	slotSignals.Put(ready)
	return slot
}

func (p *Pool) release(s *session) {
	p.mu.Lock()
	if e := p.waiters.Front(); e != nil && !s.draining && s.cause == nil {
		p.waiters.Remove(e).(chan *session) <- s
		p.mu.Unlock()
		return
	}
	s.load--
	p.stats.InFlight--
	if s.load == 0 {
		s.idleSince = time.Now()
	}
	retire := s.load == 0 && s.draining
	p.mu.Unlock()
	if retire {
		s.fail(ErrDraining)
	}
}

// Close stops dialing, interrupts pending calls and joins the I/O loops.
// User codecs run synchronously on the calling goroutine.
func (p *Pool) Close() error {
	p.mu.Lock()
	p.closed = true
	if p.dialing != nil {
		p.dialing()
	}
	p.signalLocked()
	var sockets []net.Conn
	for s := range p.sessions {
		sockets = append(sockets, s.conn)
		s.stopLocked(ErrClosed)
	}
	p.mu.Unlock()
	for _, c := range sockets {
		c.Close()
	}
	p.workers.Wait()
	return nil
}

func (p *Pool) Call(ctx context.Context, service, method string, req, rsp any, opts ...rpc.CallOption) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	o, until := p.cfg.callOptions(ctx, opts)
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	if len(p.cfg.clientChain) != 0 {
		var done completions
		ctx, done, err = begin(ctx, rpc.CallInfo{Service: service, Method: method, Codec: o.Codec}, p.cfg.clientChain)
		defer done.finishClient(&err, rsp)
		if err != nil {
			return err
		}
		until = callDeadline(ctx, until)
	}
	_, err = p.call(ctx, service, method, req, rsp, o, until, nil)
	return err
}

// Record health at the transport boundary. A codec error can itself wrap
// io.EOF or net.Error and must never quarantine a healthy instance.
type nodeHealth uint8

const (
	healthUnknown nodeHealth = iota
	nodeReached
	nodeFailed
	methodTimeout
)

func transportFailure(ctx context.Context, err error) (nodeHealth, error) {
	if ctx.Err() != nil || err == ErrBusy || err == ErrClosed {
		return healthUnknown, err
	}
	return nodeFailed, err
}

// call shares the original deadline with discovery and node selection.
func (p *Pool) call(ctx context.Context, service, method string, req, rsp any, o rpc.CallOptions, until time.Time, rtt *time.Duration) (nodeHealth, error) {
	enc, err := codec.Lookup(o.Codec)
	if err != nil {
		return healthUnknown, err
	}
	s, err := p.acquire(ctx)
	if err != nil {
		return transportFailure(ctx, err)
	}
	defer p.release(s)
	if err := ctx.Err(); err != nil {
		return healthUnknown, err
	}
	buf := p.buffers.Take(s.conn, p.cfg.limits)
	if err := p.cfg.encodeRequest(ctx, buf, service, method, o.Metadata, enc, req); err != nil {
		p.buffers.Put(buf)
		return healthUnknown, err
	}
	q := requests.Get().(*request)
	q.ctx, q.until, q.flags, q.out = ctx, until, uint16(o.Codec), buf
	if err := s.submit(q); err != nil {
		p.buffers.Put(buf)
		q.recycle()
		return transportFailure(ctx, err)
	}
	r := s.wait(q)
	if rtt != nil {
		*rtt = r.rtt
	}
	if r.buf != nil {
		// Only a delivered response guarantees the request has left both
		// the writer queue and the pending map. Abandoned requests can
		// still be referenced by a blocked writer and are left to GC.
		q.recycle()
		defer p.buffers.Put(r.buf)
	}
	if r.responseTimeout && ctx.Err() != context.Canceled {
		return methodTimeout, context.DeadlineExceeded
	}
	if err := ctx.Err(); err != nil {
		return healthUnknown, err
	}
	if !time.Now().Before(until) {
		return healthUnknown, context.DeadlineExceeded
	}
	if r.err != nil {
		if r.err == ErrDraining {
			return nodeFailed, r.err
		}
		select {
		case <-s.done:
			return transportFailure(ctx, r.err)
		default:
			return healthUnknown, r.err
		}
	}
	err = decodeResponse(r.frame, p.cfg.limits, enc, rsp, o)
	if err != nil && (p.onFailure != nil || p.cfg.decay > 0) {
		// Only a wire error may penalize the endpoint. A user decoder
		// can return any error, including a framework-shaped timeout.
		if r.frame.Header.Flags&protocol.FlagError != 0 {
			switch e := err.(type) {
			case *rpc.Error:
				return nodeReached, err
			case *Error:
				if e.Code == "deadline_exceeded" {
					return methodTimeout, err
				}
			}
		}
		return healthUnknown, err
	}
	return nodeReached, err
}
