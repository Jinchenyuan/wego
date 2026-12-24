package remoteexample

import (
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/rpc/codec"
)

func benchmarkMessages[Req, Rsp any](b *testing.B, request Req, response Rsp) {
	enc, err := codec.Lookup(codec.JSON)
	if err != nil {
		b.Fatal(err)
	}
	var req, rsp []byte
	encode := func(b *testing.B) {
		req, err = enc.MarshalAppend(req[:0], &request)
		if err != nil {
			b.Fatal(err)
		}
		rsp, err = enc.MarshalAppend(rsp[:0], &response)
		if err != nil {
			b.Fatal(err)
		}
	}
	decode := func(b *testing.B) {
		if err := enc.Unmarshal(req, new(Req)); err != nil {
			b.Fatal(err)
		}
		if err := enc.Unmarshal(rsp, new(Rsp)); err != nil {
			b.Fatal(err)
		}
	}
	encode(b)
	for _, mode := range []string{"Encode", "Decode", "RoundTrip"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req) + len(rsp)))
			for b.Loop() {
				if mode != "Decode" {
					encode(b)
				}
				if mode != "Encode" {
					decode(b)
				}
			}
		})
	}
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
