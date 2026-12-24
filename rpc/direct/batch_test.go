package direct

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Control admission independently of scheduler order. The middle caller
// leaves the queue, then each release must admit only the oldest live call.
func TestPoolFIFOHandoff(t *testing.T) {
	srv := NewMuxServer()
	entered := make(chan int, 5)
	resume := make(chan struct{}, 1)
	must(t, Register(srv, "svc", "hold", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
		entered <- *n
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-resume:
			return n, nil
		}
	}))
	p := startMux(t, srv, WithPoolSize(1), WithMaxInFlight(1), WithMaxWaiters(3))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 4)
	invoke := func(ctx context.Context, n int) {
		var got int
		err := p.Call(ctx, "svc", "hold", n, &got)
		if err == nil && got != n {
			err = ErrResponse
		}
		done <- err
	}
	go invoke(t.Context(), 0)
	if waitFor(t, entered) != 0 {
		t.Fatal("wrong first call")
	}
	for i := 1; i <= 3; i++ {
		c := t.Context()
		if i == 2 {
			c = ctx
		}
		go invoke(c, i)
		eventually(t, func() bool { return p.Stats().Waiting == i })
	}
	if err := p.Call(t.Context(), "svc", "hold", 4, new(int)); err != ErrBusy {
		t.Fatal(err)
	}
	cancel()
	if err := waitFor(t, done); err != context.Canceled {
		t.Fatal(err)
	}
	for i, want := range []int{1, 3} {
		resume <- struct{}{}
		if got := waitFor(t, entered); got != want {
			t.Fatalf("got %d want %d", got, want)
		}
		if st := p.Stats(); st.InFlight != 1 || st.Waiting != 1-i {
			t.Fatal(st)
		}
	}
	close(resume)
	for range 3 {
		must(t, waitFor(t, done))
	}
	if st := p.Stats(); st.InFlight != 0 || st.Waiting != 0 {
		t.Fatal(st)
	}
}

type batchSocket struct {
	net.Conn
	stream    bytes.Buffer
	deadlines []time.Time
	short     bool
	closed    bool
}

func (c *batchSocket) Close() error {
	c.closed = true
	return nil
}

func (c *batchSocket) SetWriteDeadline(d time.Time) error {
	c.deadlines = append(c.deadlines, d)
	return nil
}
func (c *batchSocket) Write(b []byte) (int, error) {
	if c.short {
		return 1, io.ErrShortWrite
	}
	return c.stream.Write(b)
}

func TestSessionBatch(t *testing.T) {
	for _, short := range []bool{false, true} {
		peer := &batchSocket{short: short}
		p := newPool("", configure(nil))
		s := newSession(p, peer)
		enc, err := codec.Lookup(codec.Raw)
		must(t, err)
		start := time.Now().Add(time.Second)
		makeRequest := func(ctx context.Context, n byte, size int) *request {
			b := p.buffers.Take(peer, p.cfg.limits)
			must(t, p.cfg.encodeRequest(ctx, b, "s", "m", nil, enc, bytes.Repeat([]byte{n}, size)))
			return &request{ctx: ctx, until: start.Add(-time.Duration(n) * time.Millisecond), flags: uint16(codec.Raw), out: b, reply: make(chan result, 1)}
		}
		first := makeRequest(t.Context(), 1, 1)
		ctx, cancel := context.WithCancel(t.Context())
		s.queue <- makeRequest(ctx, 2, 1)
		cancel()
		s.queue <- makeRequest(t.Context(), 3, 1)
		if !short {
			s.queue <- makeRequest(t.Context(), 4, batchBytes)
			s.queue <- makeRequest(t.Context(), 5, 1)
		}
		var batch frameBatch
		err = s.writeRequests(first, &batch)
		if batch.n != 0 || batch.bytes != 0 || batch.frames[0] != nil || batch.parts[0] != nil {
			t.Fatal("batch retained frames")
		}
		if short {
			if !errors.Is(err, io.ErrShortWrite) || len(peer.deadlines) != 1 {
				t.Fatal(err, peer.deadlines)
			}
			continue
		}
		must(t, err)
		if len(peer.deadlines) != 2 || !peer.deadlines[0].Equal(start.Add(-3*time.Millisecond)) {
			t.Fatal(peer.deadlines)
		}
		must(t, s.writeRequests(waitFor(t, s.queue), &batch))
		for i, want := range []byte{1, 3, 4, 5} {
			f, err := protocol.ReadFrame(&peer.stream, nil, p.cfg.limits)
			must(t, err)
			if f.Header.RequestID != uint64(i+1) || f.Body[0] != want {
				t.Fatal(f.Header, want)
			}
		}
		if peer.stream.Len() != 0 {
			t.Fatal("extra frame")
		}
	}
}

func TestMuxResponseBatches(t *testing.T) {
	for _, short := range []bool{false, true} {
		peer := &batchSocket{short: short}
		srv := NewMuxServer()
		m := &muxConn{s: srv, conn: peer, active: make(map[uint64]context.CancelFunc)}
		// Hold the writer so all completions join the same queue.
		n := 2*len(m.batch.frames) + 1
		replies := make([]response, n)
		for i := range replies {
			id := uint64(i + 1)
			b := srv.buffers.Take(peer, srv.cfg.limits)
			h := control(protocol.Request, id)
			h.Flags = uint16(codec.Raw)
			must(t, prepareResponse(b, h, "internal", nil))
			replies[i] = response{id, b}
			srv.handlers <- struct{}{}
			m.active[id] = func() {}
		}
		m.writes.Lock()
		done := make(chan struct{})
		go func() {
			m.respond(replies[0])
			close(done)
		}()
		eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.ready) == 1
		})
		for _, r := range replies[1:] {
			m.respond(r)
		}
		if len(srv.handlers) != n {
			t.Fatal("released queued responses before the writer took ownership")
		}
		m.writes.Unlock()
		waitFor(t, done)
		if len(srv.handlers)+len(m.active)+len(m.ready)+m.batch.n != 0 || peer.closed != short {
			t.Fatal("response cleanup failed", short)
		}
		if short {
			continue
		}
		if len(peer.deadlines) != 3 {
			t.Fatal(peer.deadlines)
		}
		for _, r := range replies {
			f, err := protocol.ReadFrame(&peer.stream, nil, srv.cfg.limits)
			must(t, err)
			if f.Header.RequestID != r.id || f.Header.Type != protocol.Response {
				t.Fatal(f.Header)
			}
		}
	}
}

func TestProtobufFailureIsolation(t *testing.T) {
	// A valid first field followed by a truncated length-delimited field.
	wire := []byte{10, 1, 'x', 10, 4, 'y'}
	m := rpc.NewMethod("echo", codec.Protobuf, echo[wrapperspb.StringValue])
	if req, err := m.DecodeRequest(wire); req != nil || !errors.Is(err, codec.ErrUnmarshal) {
		t.Fatal(req, err)
	}
	for _, mux := range []bool{false, true} {
		ln, err := net.Listen("tcp", loopback)
		must(t, err)
		defer ln.Close()
		var c rpc.Client
		if mux {
			p, err := DialPool(t.Context(), ln.Addr().String(), WithPoolSize(1))
			must(t, err)
			defer p.Close()
			c = p
		} else {
			d, err := Dial(t.Context(), ln.Addr().String())
			must(t, err)
			defer d.Close()
			c = d
		}
		peer, err := ln.Accept()
		must(t, err)
		defer peer.Close()
		must(t, peer.SetDeadline(time.Now().Add(3*time.Second)))
		done := make(chan error, 1)
		go func() {
			for _, body := range [][]byte{wire, wire, {10, 1, 'z'}} {
				f, err := protocol.ReadFrame(peer, nil, protocol.Limits{})
				if err != nil {
					done <- err
					return
				}
				h := control(protocol.Response, f.Header.RequestID)
				h.Flags = uint16(codec.Protobuf)
				if err := protocol.WriteFrame(peer, protocol.Frame{Header: h, Body: body}, protocol.Limits{}); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		dst := wrapperspb.String("keep")
		err = c.Call(t.Context(), "s", "m", wrapperspb.String("q"), dst, rpc.WithCodec(codec.Protobuf))
		if !errors.Is(err, codec.ErrUnmarshal) || dst.Value != "keep" {
			t.Fatal(err, dst)
		}
		bound := rpc.BindProtobuf[wrapperspb.StringValue](c, "s", "m", rpc.WithCodec(codec.Raw))
		if v, err := bound(t.Context(), wrapperspb.String("q")); v != nil || !errors.Is(err, codec.ErrUnmarshal) {
			t.Fatal(v, err)
		}
		if v, err := bound(t.Context(), wrapperspb.String("q")); err != nil || v.GetValue() != "z" {
			t.Fatal(v, err)
		}
		must(t, waitFor(t, done))
	}
}
