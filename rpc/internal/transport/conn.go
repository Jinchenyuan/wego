// Package transport owns the synchronous I/O and scratch space of one connection.
package transport

import (
	"io"
	"net"
	"slices"

	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

const (
	initial = 4 << 10
	retain  = 128 << 10
)

// Conn has one owner per exchange. Only Close may run concurrently.
type Conn struct {
	net.Conn
	limits     protocol.Limits
	send, recv []byte
	bodyStart  int
}

func New(c net.Conn, limits protocol.Limits) *Conn {
	return &Conn{Conn: c, limits: limits, send: make([]byte, 0, initial), recv: make([]byte, 0, initial)}
}

// Release drops large buffers before waiting for the next request.
func (c *Conn) Release() {
	if cap(c.send) > retain {
		c.send = nil
	}
	if cap(c.recv) > retain {
		c.recv = nil
	}
}

func (c *Conn) ReadHeader() (protocol.Header, error) {
	return c.ReadHeaderFrom(c.Conn)
}

// ReadHeaderFrom lets a multiplexed reader share read-ahead across frames.
func (c *Conn) ReadHeaderFrom(r io.Reader) (protocol.Header, error) {
	if cap(c.recv) < protocol.HeaderSize {
		c.recv = make([]byte, 0, initial)
	}
	c.recv = c.recv[:protocol.HeaderSize]
	if _, err := io.ReadFull(r, c.recv); err != nil {
		return protocol.Header{}, err
	}
	return protocol.DecodeHeader(c.recv, c.limits)
}

// ReadPayload reads both sections in one pass, only after ReadHeader has
// validated the sizes. Returned slices expire at Release or the next read.
func (c *Conn) ReadPayload(h protocol.Header) (protocol.Frame, error) {
	return c.ReadPayloadFrom(c.Conn, h)
}

// ReadPayloadFrom copies into this frame's private storage before dispatch.
func (c *Conn) ReadPayloadFrom(r io.Reader, h protocol.Header) (protocol.Frame, error) {
	n := int(h.MetadataLen) + int(h.BodyLen)
	c.recv = slices.Grow(c.recv, n)[:protocol.HeaderSize+n]
	if _, err := io.ReadFull(r, c.recv[protocol.HeaderSize:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return protocol.Frame{}, err
	}
	f, _, err := protocol.ParseFrame(c.recv, c.limits)
	return f, err
}

func (c *Conn) Begin() {
	if cap(c.send) < protocol.HeaderSize {
		c.send = make([]byte, 0, initial)
	}
	c.send = c.send[:protocol.HeaderSize]
	c.bodyStart = protocol.HeaderSize
}

func (c *Conn) BeginRequest(service, method string) error {
	c.Begin()
	var err error
	c.send, err = protocol.AppendRoute(c.send, service, method, c.limits)
	c.bodyStart = len(c.send)
	return err
}

func (c *Conn) Field(key, value string, user bool) error {
	appendField := protocol.AppendMetadata
	if user {
		appendField = protocol.AppendUserMetadata
	}
	// Keep space for the reserved header even if the metadata grows.
	if len(key) > protocol.MaxKey || len(value) > protocol.MaxValue {
		return protocol.ErrInvalidMetadata
	}
	c.send = slices.Grow(c.send, 3+len(key)+len(value))
	md, err := appendField(c.send[protocol.HeaderSize:], key, value, c.limits)
	c.send = c.send[:protocol.HeaderSize+len(md)]
	c.bodyStart = len(c.send)
	return err
}

// Encode appends directly after the metadata without copying the body.
func (c *Conn) Encode(enc codec.Codec, v any) error {
	var err error
	c.send, err = enc.MarshalAppend(c.send, v)
	if err != nil {
		return err
	}
	return c.limits.CheckBody(len(c.send) - c.bodyStart)
}

func (c *Conn) Seal(h protocol.Header) error {
	return protocol.SealFrame(c.send, c.bodyStart, h, c.limits)
}

func (c *Conn) WriteFrame() error {
	b := c.send
	for len(b) > 0 {
		n, err := c.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(b) {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// FrameBytes borrows the encoded frame until its owner returns the buffer.
func (c *Conn) FrameBytes() []byte { return c.send }
