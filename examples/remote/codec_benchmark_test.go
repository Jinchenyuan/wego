package remoteexample

import (
	"bytes"
	"io"
	"strings"
	"testing"

	microjson "go-micro.dev/v5/codec/json"
)

// codecBuffer stands in for go-micro's in-memory read/write buffer. The
// backing storage is reused to isolate the codec from transport buffer growth.
type codecBuffer struct{ bytes.Buffer }

func (*codecBuffer) Close() error { return nil }

type duplexBuffer struct {
	io.Reader
	io.Writer
}

func (*duplexBuffer) Close() error { return nil }

// Each operation covers the request and response of one successful RPC.
// Encode and Decode each include construction. RoundTrip creates exactly
// two codecs, one per peer, and measures all four operations together.
func benchmarkMessages[Req, Rsp any](b *testing.B, request Req, response Rsp) {
	var reqBuf, rspBuf codecBuffer
	encode := func() {
		reqBuf.Reset()
		rspBuf.Reset()
		if err := microjson.NewCodec(&reqBuf).Write(nil, &request); err != nil {
			b.Fatal(err)
		}
		if err := microjson.NewCodec(&rspBuf).Write(nil, &response); err != nil {
			b.Fatal(err)
		}
	}
	encode()
	reqBytes, rspBytes := reqBuf.Bytes(), rspBuf.Bytes()
	size := int64(len(reqBytes) + len(rspBytes))
	b.Run("RoundTrip", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		clientBuf := &duplexBuffer{Reader: &rspBuf, Writer: &reqBuf}
		serverBuf := &duplexBuffer{Reader: &reqBuf, Writer: &rspBuf}
		for b.Loop() {
			reqBuf.Reset()
			rspBuf.Reset()
			client := microjson.NewCodec(clientBuf)
			server := microjson.NewCodec(serverBuf)
			var in Req
			var out Rsp
			if err := client.Write(nil, &request); err != nil {
				b.Fatal(err)
			}
			if err := server.ReadBody(&in); err != nil {
				b.Fatal(err)
			}
			if err := server.Write(nil, &response); err != nil {
				b.Fatal(err)
			}
			if err := client.ReadBody(&out); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Encode", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			encode()
		}
	})
	b.Run("Decode", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			reqBuf.Buffer = *bytes.NewBuffer(reqBytes)
			rspBuf.Buffer = *bytes.NewBuffer(rspBytes)
			var in Req
			var out Rsp
			if err := microjson.NewCodec(&reqBuf).ReadBody(&in); err != nil {
				b.Fatal(err)
			}
			if err := microjson.NewCodec(&rspBuf).ReadBody(&out); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkOrdersCodec(b *testing.B) {
	small := Order{ID: "order-1", Status: "accepted"}
	large := Order{ID: strings.Repeat("a", 64<<10), Status: "accepted"}
	b.Run("Simple", func(b *testing.B) {
		benchmarkMessages(b, OrdersRemoteCancelRequest{Arg0: small.ID}, OrdersRemoteCancelResponse{})
	})
	b.Run("Get", func(b *testing.B) {
		benchmarkMessages(b, OrdersRemoteGetRequest{Arg0: small.ID}, OrdersRemoteGetResponse{Result: small})
	})
	b.Run("Struct", func(b *testing.B) {
		benchmarkMessages(b, OrdersRemotePreviewRequest{Arg0: small}, OrdersRemotePreviewResponse{Result: small})
	})
	b.Run("Large", func(b *testing.B) {
		req, rsp := OrdersRemotePreviewRequest{Arg0: large}, OrdersRemotePreviewResponse{Result: large}
		benchmarkMessages(b, req, rsp)
		benchmarkFrameCosts(b, req, rsp)
	})
	b.Run("Multi", func(b *testing.B) {
		v := detailedOrder()
		req, rsp := DetailedRequest{Arg0: v}, DetailedResponse{Result: v}
		benchmarkMessages(b, req, rsp)
		benchmarkFrameCosts(b, req, rsp)
	})
}
