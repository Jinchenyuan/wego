package transport

import (
	"net"
	"sync"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

// Buffers lends the scratch space for one frame to a reader, writer or
// handler. Transfer ownership with the frame and return it after decoding.
type Buffers struct {
	pool sync.Pool
}

func (b *Buffers) Take(c net.Conn, limits protocol.Limits) *Conn {
	buf, _ := b.pool.Get().(*Conn)
	if buf == nil {
		buf = &Conn{}
	}
	buf.Conn = c
	buf.limits = limits
	return buf
}

func (b *Buffers) Put(buf *Conn) {
	buf.Release()
	buf.Conn = nil
	b.pool.Put(buf)
}
