package micro

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/remote"

	"go-micro.dev/v5/codec"
	microjson "go-micro.dev/v5/codec/json"
	"google.golang.org/protobuf/proto"
)

// go-micro v5.19.1 has already framed a unary RPC by the time it calls
// ReadHeader. Avoid growing a second streaming decoder buffer for large
// frames. Keep the native JSON writer and stream/protobuf behavior.
type rpcJSONCodec struct {
	microjson.Codec
	body         []byte
	responseSize int
}

func newRPCJSONCodec(conn io.ReadWriteCloser) codec.Codec {
	return &rpcJSONCodec{Codec: microjson.Codec{
		Conn: conn, Encoder: json.NewEncoder(conn), Decoder: json.NewDecoder(conn),
	}}
}

const largeJSONFrame = 16 << 10

func (c *rpcJSONCodec) ReadHeader(m *codec.Message, kind codec.MessageType) error {
	c.body, c.responseSize = nil, 0
	if kind == codec.Request && len(m.Body) >= largeJSONFrame && isUnaryRPC(m.Header) {
		c.body = m.Body
	} else if kind == codec.Response {
		// The client exposes only its in-memory frame reader. Bound the
		// allocation hint and never use a header to determine framing.
		n, err := strconv.Atoi(m.Header["Content-Length"])
		if err == nil && n >= largeJSONFrame && n <= 1<<20 && isUnaryRPC(m.Header) {
			c.responseSize = n
		}
	}
	return c.Codec.ReadHeader(m, kind)
}

func (c *rpcJSONCodec) ReadBody(dst any) error {
	body, size := c.body, c.responseSize
	c.body, c.responseSize = nil, 0
	if _, pb := dst.(proto.Message); pb || dst == nil || (body == nil && size == 0) {
		return c.Codec.ReadBody(dst)
	}
	if size != 0 {
		// Leave room for ReadFrom's final EOF probe.
		buf := bytes.NewBuffer(make([]byte, 0, size+bytes.MinRead))
		if _, err := buf.ReadFrom(c.Conn); err != nil {
			return err
		}
		body = buf.Bytes()
	}
	if dec, ok := dst.(interface{ WegoDecodeJSON(remote.JSONReader) bool }); ok && dec.WegoDecodeJSON(body) {
		return nil
	}
	err := json.Unmarshal(body, dst)
	// Decoder.Decode accepts a first value followed by extra input and
	// reports truncated input as unexpected EOF. Retry only when the whole
	// frame failed syntax validation, before any user unmarshaler ran.
	if _, syntax := err.(*json.SyntaxError); syntax && !json.Valid(body) {
		return json.NewDecoder(bytes.NewReader(body)).Decode(dst)
	}
	return err
}

type generatedEncoder interface {
	WegoEncodeJSON(*remote.JSONWriter) bool
}

var jsonWriters = sync.Pool{New: func() any {
	w := make(remote.JSONWriter, 0, 16<<10)
	return &w
}}

func (c *rpcJSONCodec) Write(m *codec.Message, v any) error {
	if req, ok := v.(*rpcJSONRequest); ok {
		return req.encode(func(value any) error {
			if err := c.writeJSON(m, value); err != nil {
				return err
			}
			// The pool lookup, dial and encoding happened after the call
			// wrapper. Refresh the budget in this frame's private headers.
			if deadline, ok := req.ctx.Deadline(); ok && m.Header != nil {
				left := time.Until(deadline)
				if left <= 0 {
					return context.DeadlineExceeded
				}
				limit, _ := strconv.ParseInt(m.Header["Timeout"], 10, 64)
				if left.Nanoseconds() < limit {
					m.Header[budgetHeader] = strconv.FormatInt(left.Nanoseconds(), 10)
				}
			}
			return nil
		})
	}
	return c.writeJSON(m, v)
}

func (c *rpcJSONCodec) writeJSON(m *codec.Message, v any) error {
	enc, ok := v.(generatedEncoder)
	if !ok {
		return c.Codec.Write(m, v)
	}
	w := jsonWriters.Get().(*remote.JSONWriter)
	defer func() {
		if cap(*w) <= 128<<10 {
			*w = (*w)[:0]
			jsonWriters.Put(w)
		}
	}()
	if !enc.WegoEncodeJSON(w) {
		return c.Codec.Write(m, v)
	}
	*w = append(*w, '\n')
	n, err := c.Conn.Write(*w)
	if err == nil && n != len(*w) {
		return io.ErrShortWrite
	}
	return err
}
