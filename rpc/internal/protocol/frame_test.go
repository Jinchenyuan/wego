package protocol

import (
	"bytes"
	"errors"
	"io"
	"math"
	"testing"
	"testing/iotest"
)

func request() Frame {
	return Frame{
		Header:   Header{Magic: Magic, Version: Version, Type: Request, Flags: CodecJSON, RequestID: 7, Timeout: 123},
		Metadata: []byte("\x07\x00\x06serviceorders\x06\x00\x03methodGet"),
		Body:     []byte("{}"),
	}
}

func TestFrameWire(t *testing.T) {
	want := []byte("WG\x01\x01\x00\x01\x00\x1c\x00\x00\x00\x00\x00\x00\x00\x07\x00\x00\x00\x02\x00\x00\x00\x7b" +
		"\x07\x00\x06serviceorders\x06\x00\x03methodGet{}")
	f := request()
	f.Header.MetadataLen, f.Header.BodyLen = 1, 27
	wire, err := AppendFrame([]byte{1}, f, Limits{})
	if err != nil || wire[0] != 1 || !bytes.Equal(wire[1:], want) {
		t.Fatalf("%x, %v", wire, err)
	}
	b := append(wire[1:], want...)
	for range 2 {
		got, n, err := ParseFrame(b, Limits{})
		if err != nil || n != len(want) || !bytes.Equal(got.Body, f.Body) || !bytes.Equal(got.Metadata, f.Metadata) {
			t.Fatal(got, n, err)
		}
		if cap(got.Body) != len(got.Body) || cap(got.Metadata) != len(got.Metadata) {
			t.Fatal("uncapped frame view")
		}
		b[n-1] = '!'
		if got.Body[1] != '!' {
			t.Fatal("body was copied")
		}
		b = b[n:]
	}
}

func TestFrameTypes(t *testing.T) {
	var frames []Frame
	for _, typ := range []MessageType{Cancel, Ping, Pong, GoAway} {
		h := Header{Magic: Magic, Version: Version, Type: typ}
		if typ == Cancel {
			h.RequestID = 1
		}
		frames = append(frames, Frame{Header: h})
	}
	for _, c := range []uint16{CodecJSON, CodecRaw, CodecProtobuf} {
		f := request()
		f.Header.Flags = c
		if c == CodecProtobuf {
			f.Body = nil
		}
		frames = append(frames, f)
		f.Header.Type, f.Header.Timeout, f.Metadata = Response, 0, nil
		frames = append(frames, f)
		f.Header.Flags |= FlagError
		f.Body = nil
		f.Metadata = []byte("\x0a\x00\x04error-codebusy")
		frames = append(frames, f)
	}
	var buf bytes.Buffer
	for _, f := range frames {
		if err := WriteFrame(&buf, f, Limits{}); err != nil {
			t.Fatal(err)
		}
	}
	r := iotest.OneByteReader(&buf)
	for _, f := range frames {
		got, err := ReadFrame(r, nil, Limits{})
		h, _ := f.checkedHeader(Limits{})
		if err != nil || got.Header != h || !bytes.Equal(f.Metadata, got.Metadata) || !bytes.Equal(f.Body, got.Body) {
			t.Fatal(got, err)
		}
	}
	if _, err := ReadFrame(r, nil, Limits{}); err != io.EOF {
		t.Fatal(err)
	}
}

func TestFrameLimits(t *testing.T) {
	f := request()
	for _, size := range []int{0, 1, 64 << 10, 1 << 20, DefaultMaxBody} {
		f.Body = bytes.Repeat([]byte{'x'}, size)
		wire, err := AppendFrame(nil, f, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		got, n, err := ParseFrame(wire, Limits{})
		if err != nil || n != len(wire) || !bytes.Equal(got.Body, f.Body) {
			t.Fatal(size, err)
		}
	}
	if _, err := AppendFrame(nil, f, Limits{MaxBody: 1024}); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatal(err)
	}
	if err := (Limits{}).check(math.MaxUint64, 0); !errors.Is(err, ErrMetadataTooLarge) {
		t.Fatal(err)
	}
	if err := (Limits{}).check(0, math.MaxUint64); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatal(err)
	}
	h := f.Header
	h.BodyLen = math.MaxUint32
	var header [HeaderSize]byte
	putHeader(header[:], h)
	if _, err := ReadFrame(bytes.NewReader(header[:]), nil, Limits{}); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatal(err)
	}
}

func TestFrameMetadataValidation(t *testing.T) {
	f := request()
	for _, md := range []string{"", "\x06\x00\x01methodx", "\x07\x00\x01servicex", "\x07\x00\x00service\x06\x00\x01methodx", string(f.Metadata) + "\x0a\x00\x01error-codex"} {
		f.Metadata = []byte(md)
		if _, err := AppendFrame(nil, f, Limits{}); !errors.Is(err, ErrInvalidMetadata) {
			t.Fatal(md, err)
		}
	}
	f.Header.Type, f.Header.Timeout, f.Metadata = Response, 0, nil
	f.Body = nil
	f.Header.Flags |= FlagError
	var w bytes.Buffer
	if err := WriteFrame(&w, f, Limits{}); !errors.Is(err, ErrInvalidMetadata) || w.Len() != 0 {
		t.Fatal(err)
	}
	wire, _ := AppendFrame(nil, request(), Limits{})
	wire[HeaderSize+3] = 'S'
	if _, n, err := ParseFrame(wire, Limits{}); !errors.Is(err, ErrInvalidMetadata) || n != 0 {
		t.Fatal(n, err)
	}
	if _, err := ReadFrame(bytes.NewReader(wire), nil, Limits{}); !errors.Is(err, ErrInvalidMetadata) {
		t.Fatal(err)
	}
}

func TestFrameTruncation(t *testing.T) {
	wire, _ := AppendFrame(nil, request(), Limits{})
	for i := range wire {
		f, n, err := ParseFrame(wire[:i], Limits{})
		if !errors.Is(err, ErrIncompleteFrame) || n != 0 || f.Body != nil || f.Metadata != nil {
			t.Fatal(i, n, err)
		}
		want := io.ErrUnexpectedEOF
		if i == 0 {
			want = io.EOF
		}
		got, err := ReadFrame(bytes.NewReader(wire[:i]), nil, Limits{})
		if err != want || got.Metadata != nil || got.Body != nil {
			t.Fatal(i, err)
		}
	}
	failure := errors.New("read failure")
	if _, err := ReadFrame(io.MultiReader(bytes.NewReader(wire[:len(wire)-1]), iotest.ErrReader(failure)), nil, Limits{}); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	scratch := make([]byte, 0, len(wire))
	got, err := ReadFrame(bytes.NewReader(wire), scratch, Limits{})
	if err != nil || &got.Metadata[0] != &scratch[:1][0] {
		t.Fatal("did not reuse scratch", err)
	}
}

type writeFunc func([]byte) (int, error)

func (w writeFunc) Write(p []byte) (int, error) { return w(p) }

func TestFrameShortWrites(t *testing.T) {
	f := request()
	wire, _ := AppendFrame(nil, f, Limits{})
	var out bytes.Buffer
	short := writeFunc(func(p []byte) (int, error) { return out.Write(p[:1]) })
	if err := WriteFrame(short, f, Limits{}); err != nil || !bytes.Equal(out.Bytes(), wire) {
		t.Fatal(err)
	}
	if err := WriteFrame(writeFunc(func([]byte) (int, error) { return 0, nil }), f, Limits{}); err != io.ErrShortWrite {
		t.Fatal(err)
	}
	failure := errors.New("write failure")
	if err := WriteFrame(writeFunc(func([]byte) (int, error) { return 1, failure }), f, Limits{}); !errors.Is(err, failure) {
		t.Fatal(err)
	}
}
