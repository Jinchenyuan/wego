package direct

import (
	"io"
	"net"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

// One bounded scatter/gather vector per writer. Large frames go alone.
const batchBytes = 32 << 10

type frameBatch struct {
	frames   [16]*transport.Conn
	parts    [16][]byte
	n, bytes int
}

func (b *frameBatch) full(frame *transport.Conn) bool {
	return b.n > 0 && (b.n == len(b.frames) || b.bytes+len(frame.FrameBytes()) > batchBytes)
}

func (b *frameBatch) add(frame *transport.Conn) {
	b.frames[b.n] = frame
	b.parts[b.n] = frame.FrameBytes()
	b.n++
	b.bytes += len(frame.FrameBytes())
}

// flush owns every submitted frame, including on partial writes. Any
// error is fatal to the session. Never replay a partially sent batch.
func (b *frameBatch) flush(c net.Conn, deadline time.Time, pool *transport.Buffers) error {
	if b.n == 0 {
		return nil
	}
	err := c.SetWriteDeadline(deadline)
	if err == nil {
		if b.n == 1 {
			err = b.frames[0].WriteFrame()
		} else {
			parts := net.Buffers(b.parts[:b.n])
			var n int64
			n, err = parts.WriteTo(c)
			if err == nil && n != int64(b.bytes) {
				err = io.ErrShortWrite
			}
		}
	}
	for i, frame := range b.frames[:b.n] {
		pool.Put(frame)
		b.frames[i] = nil
		b.parts[i] = nil
	}
	b.n, b.bytes = 0, 0
	return err
}
