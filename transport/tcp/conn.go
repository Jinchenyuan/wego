package tcp

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

// Keep the two per-operation deadlines independent. An idle timer also
// covers handlers that are not currently blocked in Read or Write.
type managedConn struct {
	net.Conn
	opts   *options
	cancel context.CancelFunc
	mu     sync.Mutex
	timer  *time.Timer
	last   time.Time
}

func newConn(raw net.Conn, opts *options, cancel context.CancelFunc) *managedConn {
	c := &managedConn{Conn: raw, opts: opts, cancel: cancel}
	if opts.IdleTimeout > 0 {
		c.mu.Lock()
		c.last = time.Now()
		c.timer = time.AfterFunc(opts.IdleTimeout, c.expire)
		c.mu.Unlock()
	}
	return c
}

// Reschedule only on a timer tick, not on every packet.
func (c *managedConn) expire() {
	c.mu.Lock()
	if c.timer == nil {
		c.mu.Unlock()
		return
	}
	if left := c.opts.IdleTimeout - time.Since(c.last); left > 0 {
		c.timer.Reset(left)
		c.mu.Unlock()
		return
	}
	c.timer = nil
	c.mu.Unlock()
	c.cancel()
	_ = c.Conn.Close()
}

func (c *managedConn) Close() error {
	if c.opts.IdleTimeout > 0 {
		c.mu.Lock()
		if c.timer != nil {
			c.timer.Stop()
			c.timer = nil
		}
		c.mu.Unlock()
	}
	c.cancel()
	return c.Conn.Close()
}

func (c *managedConn) record(n int, err error) {
	if n > 0 && c.opts.IdleTimeout > 0 {
		c.mu.Lock()
		c.last = time.Now()
		c.mu.Unlock()
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		log.Printf("tcp connection I/O: %v", err)
	}
}

func (c *managedConn) Read(p []byte) (int, error) {
	if d := c.opts.ReadTimeout; d > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(d))
	}
	n, err := c.Conn.Read(p)
	c.record(n, err)
	return n, err
}

func (c *managedConn) Write(p []byte) (int, error) {
	if d := c.opts.WriteTimeout; d > 0 {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(d))
	}
	n, err := c.Conn.Write(p)
	c.record(n, err)
	return n, err
}
