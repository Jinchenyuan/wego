package rpc_test

import (
	"testing"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
)

func TestWithCodec(t *testing.T) {
	var o rpc.CallOptions
	if o.Codec != codec.None {
		t.Fatal("expected method default")
	}
	for _, typ := range []codec.Type{codec.Protobuf, codec.Raw, codec.JSON} {
		rpc.WithCodec(typ)(&o)
		if o.Codec != typ {
			t.Fatal(o.Codec)
		}
	}
}
