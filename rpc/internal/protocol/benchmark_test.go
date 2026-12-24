package protocol

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

func TestFramingAllocations(t *testing.T) {
	f := request()
	wire, err := AppendFrame(nil, f, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	h, err := DecodeHeader(wire, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var header [HeaderSize]byte
	dst := make([]byte, 0, len(wire))
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"EncodeHeader", func() error { return EncodeHeader(header[:], h, Limits{}) }},
		{"DecodeHeader", func() error { _, err := DecodeHeader(wire, Limits{}); return err }},
		{"ParseFrame", func() error { _, _, err := ParseFrame(wire, Limits{}); return err }},
		{"AppendFrame", func() error { _, err := AppendFrame(dst, f, Limits{}); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := testing.AllocsPerRun(1000, func() {
				if err := tc.run(); err != nil {
					panic(err)
				}
			})
			if n != 0 {
				t.Fatalf("got %v allocations", n)
			}
		})
	}
}

func BenchmarkHeader(b *testing.B) {
	h := request().Header
	var wire [HeaderSize]byte
	putHeader(wire[:], h)
	b.Run("Encode", func(b *testing.B) {
		for b.Loop() {
			if err := EncodeHeader(wire[:], h, Limits{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Decode", func(b *testing.B) {
		for b.Loop() {
			if _, err := DecodeHeader(wire[:], Limits{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkMetadata(b *testing.B) {
	md := request().Metadata
	b.Run("AppendRoute", func(b *testing.B) {
		dst := make([]byte, 0, 128)
		for b.Loop() {
			if _, err := AppendRoute(dst, "orders", "Get", Limits{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("DecodeRequest", func(b *testing.B) {
		for b.Loop() {
			if _, _, _, err := DecodeRequestMetadata(md, Limits{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Append", func(b *testing.B) {
		dst := make([]byte, 0, 128)
		for b.Loop() {
			m, err := AppendMetadata(dst, Service, "orders", Limits{})
			if err != nil {
				b.Fatal(err)
			}
			if _, err := AppendMetadata(m, Method, "Get", Limits{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Decode", func(b *testing.B) {
		for b.Loop() {
			if _, err := DecodeMetadata(md, Limits{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkFrame(b *testing.B) {
	for _, size := range []int{128, 64 << 10} {
		f := request()
		f.Body = make([]byte, size)
		wire, err := AppendFrame(nil, f, Limits{})
		if err != nil {
			b.Fatal(err)
		}
		dst := make([]byte, 0, len(wire))
		var reader bytes.Reader
		for _, tc := range []struct {
			name string
			run  func() error
		}{
			{"Append", func() error { _, err := AppendFrame(dst, f, Limits{}); return err }},
			{"Parse", func() error { _, _, err := ParseFrame(wire, Limits{}); return err }},
			{"ReadNew", func() error { reader.Reset(wire); _, err := ReadFrame(&reader, nil, Limits{}); return err }},
			{"ReadReuse", func() error { reader.Reset(wire); _, err := ReadFrame(&reader, dst, Limits{}); return err }},
			{"Write", func() error { return WriteFrame(io.Discard, f, Limits{}) }},
		} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, size), func(b *testing.B) {
				b.SetBytes(int64(len(wire)))
				for b.Loop() {
					if err := tc.run(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
