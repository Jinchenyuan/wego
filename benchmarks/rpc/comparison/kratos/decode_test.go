//go:build linux

package comparison

import (
	"bytes"
	"testing"

	"github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kratos/pb"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"google.golang.org/protobuf/proto"
)

// BenchmarkDecode isolates one successful decode. Direct unmarshal is a
// reference cost only. The Wego codec also preserves the target on error.
func BenchmarkDecode(b *testing.B) {
	c, err := codec.Lookup(codec.Protobuf)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		msg  proto.Message
	}{
		{"Get", &pb.Order{Id: "order-0001", Status: "accepted"}},
		{"Bytes", &pb.Label{Data: bytes.Repeat([]byte{0, 1, 128, 255}, 16<<10)}},
		{"Rows", detailsRequest()},
	} {
		data, err := proto.Marshal(tc.msg)
		if err != nil {
			b.Fatal(err)
		}
		for _, decoder := range []struct {
			name string
			fn   func([]byte, proto.Message) error
		}{
			{"Direct", proto.Unmarshal},
			{"Wego", func(wire []byte, dst proto.Message) error { return c.Unmarshal(wire, dst) }},
		} {
			b.Run(tc.name+"/"+decoder.name, func(b *testing.B) {
				dst := tc.msg.ProtoReflect().New().Interface()
				b.ReportAllocs()
				for b.Loop() {
					if err := decoder.fn(data, dst); err != nil {
						b.Fatal(err)
					}
				}
				if !proto.Equal(tc.msg, dst) {
					b.Fatal("decode mismatch")
				}
			})
		}
	}
}
