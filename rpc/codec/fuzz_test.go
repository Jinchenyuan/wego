package codec

import (
	"encoding/json"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func FuzzJSONCodec(f *testing.F) {
	f.Add([]byte(`{"id":"abc","items":[1,null]}`))
	f.Add([]byte(`{"id":`))
	c, _ := Lookup(JSON)
	f.Fuzz(func(t *testing.T, data []byte) {
		var v, std any
		err := c.Unmarshal(data, &v)
		if (err == nil) != (json.Unmarshal(data, &std) == nil) {
			t.Fatal("disagrees with encoding/json")
		}
		if err == nil {
			out, err := c.MarshalAppend(nil, v)
			if err != nil || !json.Valid(out) {
				t.Fatalf("re-encode: %v", err)
			}
		}
	})
}

func FuzzProtobufCodec(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x1a, 1, 'x'})
	f.Add([]byte{0x32, 0xff})
	c, _ := Lookup(Protobuf)
	f.Fuzz(func(t *testing.T, data []byte) {
		var got, want structpb.Value
		err := c.Unmarshal(data, &got)
		if (err == nil) != (proto.Unmarshal(data, &want) == nil) {
			t.Fatal("disagrees with protobuf")
		}
		if err == nil && !proto.Equal(&got, &want) {
			t.Fatal("decoded message changed")
		}
	})
}
