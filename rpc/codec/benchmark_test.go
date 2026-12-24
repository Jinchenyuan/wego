package codec

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

func BenchmarkCodec(b *testing.B) {
	// encoding/json and protobuf encode the same exported Value field.
	for _, size := range []int{128, 64 << 10} {
		s := strings.Repeat("x", size)
		for _, tc := range []struct {
			name     string
			kind     Type
			src, dst any
		}{
			{"JSON", JSON, wrapperspb.String(s), new(wrapperspb.StringValue)},
			{"Protobuf", Protobuf, wrapperspb.String(s), new(wrapperspb.StringValue)},
			{"Raw", Raw, []byte(s), new([]byte)},
		} {
			c, err := Lookup(tc.kind)
			if err != nil {
				b.Fatal(err)
			}
			wire, err := c.MarshalAppend(nil, tc.src)
			if err != nil {
				b.Fatal(err)
			}
			scratch := make([]byte, 0, len(wire))
			for _, op := range []string{"Encode", "Decode", "RoundTrip"} {
				b.Run(fmt.Sprintf("%s/%d/%s", tc.name, size, op), func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(wire)))
					for b.Loop() {
						data := wire
						if op != "Decode" {
							var err error
							data, err = c.MarshalAppend(scratch, tc.src)
							if err != nil {
								b.Fatal(err)
							}
						}
						if op != "Encode" {
							if err := c.Unmarshal(data, tc.dst); err != nil {
								b.Fatal(err)
							}
						}
					}
					b.ReportMetric(float64(len(wire)), "wire-B/op")
				})
			}
		}
	}
}
