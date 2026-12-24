package transport

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

type fragmentConn struct {
	net.Conn
	stream bytes.Buffer
	chunk  int
}

func (c *fragmentConn) Read(b []byte) (int, error)  { return c.stream.Read(b[:min(len(b), c.chunk)]) }
func (c *fragmentConn) Write(b []byte) (int, error) { return c.stream.Write(b[:min(len(b), c.chunk)]) }

func TestConnectionBuffers(t *testing.T) {
	var limits protocol.Limits
	peer := &fragmentConn{chunk: 7}
	c := New(peer, limits)
	enc, _ := codec.Lookup(codec.Raw)
	h := protocol.Header{Magic: protocol.Magic, Version: 1, Type: protocol.Request, RequestID: 1, Flags: protocol.CodecRaw}
	if cap(c.recv) != initial || cap(c.send) != initial {
		t.Fatal("initial buffer")
	}
	want := bytes.Repeat([]byte{123}, retain+1)
	for range 2 {
		c.Begin()
		for k, v := range map[string]string{"service": "svc", "method": "m", "app": strings.Repeat("a", 5000)} {
			if err := c.Field(k, v, k == "app"); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Encode(enc, want); err != nil {
			t.Fatal(err)
		}
		if err := c.Seal(h); err != nil {
			t.Fatal(err)
		}
		if err := c.WriteFrame(); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		got, err := c.ReadHeader()
		if err != nil {
			t.Fatal(err)
		}
		f, err := c.ReadPayload(got)
		if err != nil || !bytes.Equal(f.Body, want) || cap(f.Body) != len(f.Body) {
			t.Fatal(err)
		}
		c.Release()
		if cap(c.recv) > retain || cap(c.send) > retain {
			t.Fatal("retained large buffer")
		}
	}
	if peer.stream.Len() != 0 {
		t.Fatal("leftover frame")
	}
	peer.chunk = 0
	c.Begin()
	if err := c.WriteFrame(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
}

func TestRejectBeforeGrowing(t *testing.T) {
	peer := &fragmentConn{chunk: 24}
	h := protocol.Header{Magic: protocol.Magic, Version: 1, Type: protocol.Response, RequestID: 1, Flags: protocol.CodecRaw, BodyLen: 1 << 30}
	buf := make([]byte, protocol.HeaderSize)
	if err := protocol.EncodeHeader(buf, h, protocol.Limits{MaxBody: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	peer.stream.Write(buf)
	c := New(peer, protocol.Limits{})
	if _, err := c.ReadHeader(); !errors.Is(err, protocol.ErrBodyTooLarge) || cap(c.recv) != initial {
		t.Fatal(err)
	}
}
