package protocol

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"
)

func TestHeaderWire(t *testing.T) {
	h := Header{
		Magic: Magic, Version: Version, Type: Request, Flags: CodecProtobuf,
		MetadataLen: 0x0607, RequestID: 0x08090a0b0c0d0e0f,
		BodyLen: 0x00111213, Timeout: 0x14151617,
	}
	wire := []byte{0x57, 0x47, 1, 1, 0, 3, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 0, 17, 18, 19, 20, 21, 22, 23}
	var b [HeaderSize]byte
	if err := EncodeHeader(b[:], h, Limits{}); err != nil || !bytes.Equal(b[:], wire) {
		t.Fatalf("header %x, %v", b, err)
	}
	got, err := DecodeHeader(wire, Limits{})
	if err != nil || got != h {
		t.Fatalf("got %+v, %v", got, err)
	}
	for i := range wire {
		if _, err := DecodeHeader(wire[:i], Limits{}); !errors.Is(err, ErrIncompleteFrame) {
			t.Fatal(i, err)
		}
		if err := EncodeHeader(b[:i], h, Limits{}); !errors.Is(err, io.ErrShortBuffer) {
			t.Fatal(i, err)
		}
	}
	if !bytes.Equal(b[:], wire) {
		t.Fatal("short write changed destination")
	}
}

func TestInvalidHeaders(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Header)
		want   error
	}{
		{"magic", func(h *Header) { h.Magic++ }, ErrInvalidMagic},
		{"version", func(h *Header) { h.Version++ }, ErrUnsupportedVersion},
		{"stream", func(h *Header) { h.Type = StreamData }, ErrUnsupportedMessageType},
		{"unknown", func(h *Header) { h.Type = 255 }, ErrUnsupportedMessageType},
		{"zero id", func(h *Header) { h.RequestID = 0 }, ErrInvalidRequestID},
		{"no codec", func(h *Header) { h.Flags = 0 }, ErrInvalidFlags},
		{"unsupported codec", func(h *Header) { h.Flags = 4 }, ErrInvalidFlags},
		{"compression", func(h *Header) { h.Flags |= 0x10 }, ErrInvalidFlags},
		{"reserved", func(h *Header) { h.Flags |= 0x8000 }, ErrInvalidFlags},
		{"request error", func(h *Header) { h.Flags |= FlagError }, ErrInvalidFlags},
		{"response timeout", func(h *Header) { h.Type = Response; h.Timeout = 1 }, ErrInvalidTimeout},
		{"error body", func(h *Header) { h.Type = Response; h.Flags |= FlagError; h.BodyLen = 1 }, ErrInvalidPayload},
		{"ping id", func(h *Header) { h.Type = Ping; h.Flags = 0 }, ErrInvalidRequestID},
		{"cancel id", func(h *Header) { h.Type = Cancel; h.Flags = 0; h.RequestID = 0 }, ErrInvalidRequestID},
		{"cancel codec", func(h *Header) { h.Type = Cancel }, ErrInvalidFlags},
		{"cancel meta", func(h *Header) { h.Type = Cancel; h.Flags = 0; h.MetadataLen = 1 }, ErrInvalidPayload},
		{"length", func(h *Header) { h.BodyLen = math.MaxUint32 }, ErrBodyTooLarge},
		{"metadata", func(h *Header) { h.MetadataLen = DefaultMaxMetadata + 1 }, ErrMetadataTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Header{Magic: Magic, Version: Version, Type: Request, RequestID: 1, Flags: CodecJSON}
			tc.change(&h)
			var b [HeaderSize]byte
			if err := EncodeHeader(b[:], h, Limits{}); !errors.Is(err, tc.want) {
				t.Fatalf("encode %v", err)
			}
			putHeader(b[:], h)
			if _, err := DecodeHeader(b[:], Limits{}); !errors.Is(err, tc.want) {
				t.Fatalf("decode %v", err)
			}
		})
	}
}

func TestTimeoutMillis(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want uint32
	}{
		{-1, 0}, {0, 0}, {1, 1}, {time.Millisecond, 1}, {time.Millisecond + 1, 2},
		{time.Duration(math.MaxUint32) * time.Millisecond, math.MaxUint32}, {math.MaxInt64, math.MaxUint32},
	} {
		got, err := TimeoutMillis(tc.d)
		if got != tc.want || (tc.d <= 0 && !errors.Is(err, context.DeadlineExceeded)) || (tc.d > 0 && err != nil) {
			t.Errorf("%v: %d, %v", tc.d, got, err)
		}
	}
}

func TestFrameSizeFitsHost(t *testing.T) {
	// Raising both limits to wire maxima must never make the total wrap.
	limits := Limits{MaxMetadata: math.MaxUint16, MaxBody: math.MaxUint32}
	h := Header{Magic: Magic, Version: Version, Type: Response, Flags: CodecRaw, RequestID: 1,
		MetadataLen: math.MaxUint16, BodyLen: math.MaxUint32}
	var wire [HeaderSize]byte
	putHeader(wire[:], h)
	want := ErrIncompleteFrame
	if math.MaxInt == math.MaxInt32 {
		want = ErrFrameTooLarge
	}
	if _, n, err := ParseFrame(wire[:], limits); !errors.Is(err, want) || n != 0 {
		t.Fatalf("got n=%d err=%v, want %v", n, err, want)
	}
}
