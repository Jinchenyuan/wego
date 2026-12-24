package protocol

import (
	"bytes"
	"maps"
	"testing"
)

func FuzzDecodeHeader(f *testing.F) {
	f.Add([]byte("WG\x01\x04" + string(make([]byte, 20))))
	f.Add([]byte("WG"))
	f.Fuzz(func(t *testing.T, data []byte) {
		h, err := DecodeHeader(data, Limits{})
		if err != nil {
			return
		}
		var out [HeaderSize]byte
		if err := EncodeHeader(out[:], h, Limits{}); err != nil || !bytes.Equal(data[:HeaderSize], out[:]) {
			t.Fatalf("header round trip: %v", err)
		}
	})
}

func FuzzParseFrame(f *testing.F) {
	for _, h := range []Header{
		{Magic: Magic, Version: Version, Type: Ping},
		{Magic: Magic, Version: Version, Type: Response, RequestID: 1, Flags: CodecProtobuf},
		{Magic: Magic, Version: Version, Type: Request, RequestID: 1, Flags: CodecJSON},
	} {
		frame := Frame{Header: h}
		if h.Type == Request {
			frame.Metadata = []byte("\x07\x00\x01servicea\x06\x00\x01methodb")
			frame.Body = []byte("{}")
		}
		b, err := AppendFrame(nil, frame, Limits{})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		frame, n, err := ParseFrame(data, Limits{})
		if err != nil {
			if n != 0 || frame.Body != nil || frame.Metadata != nil {
				t.Fatal("partial frame")
			}
			return
		}
		out, err := AppendFrame(nil, frame, Limits{})
		if err != nil || !bytes.Equal(out, data[:n]) {
			t.Fatalf("frame round trip: %v", err)
		}
	})
}

func FuzzDecodeMetadata(f *testing.F) {
	f.Add([]byte("\x01\x00\x03k值"))
	f.Add([]byte("\x01\x00\x00k\x01\x00\x00k"))
	f.Add([]byte("\x06\x00\x01methodb\x01\x00\x00k\x07\x00\x01servicea"))
	f.Fuzz(func(t *testing.T, data []byte) {
		md, err := DecodeMetadata(data, Limits{})
		s, m, fields, routeErr := DecodeRequestMetadata(data, Limits{})
		_, hasMessage := md[ErrorMessage]
		validRequest := err == nil && md[Service] != "" && md[Method] != "" && md[ErrorCode] == "" && !hasMessage
		if validRequest != (routeErr == nil) {
			t.Fatal("route validation disagrees with metadata", routeErr)
		}
		if err != nil {
			return
		}
		var b []byte
		for k, v := range md {
			b, err = AppendMetadata(b, k, v, Limits{})
			if err != nil {
				t.Fatal(err)
			}
		}
		if len(b) != len(data) {
			t.Fatal("lost fields")
		}
		if validRequest {
			wantS, wantM := md[Service], md[Method]
			delete(md, Service)
			delete(md, Method)
			if s != wantS || m != wantM || !maps.Equal(md, fields) {
				t.Fatal("request metadata differs from generic decode")
			}
		}
	})
}
