package codec

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestLookup(t *testing.T) {
	for _, kind := range []Type{JSON, Raw, Protobuf} {
		c, err := Lookup(kind)
		if err != nil || c.Type() != kind {
			t.Fatalf("codec %d: %v", kind, err)
		}
	}
	for _, kind := range []Type{None, 4, 255} {
		if c, err := Lookup(kind); c != nil || !errors.Is(err, ErrUnsupportedCodec) {
			t.Fatal(kind, c, err)
		}
	}
}

func TestProtobufInterop(t *testing.T) {
	c, _ := Lookup(Protobuf)
	record, err := structpb.NewStruct(map[string]any{
		"id": "订单", "items": []any{true, nil, 12.5, map[string]any{"name": "apple"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	unknown := protowire.AppendTag(nil, 100, protowire.VarintType)
	unknown = protowire.AppendVarint(unknown, 42)
	record.ProtoReflect().SetUnknown(unknown)
	for _, src := range []proto.Message{
		&emptypb.Empty{}, wrapperspb.String(""), wrapperspb.String(strings.Repeat("x", 64<<10)),
		wrapperspb.Bytes([]byte{0, 1, 255}), record, structpb.NewNullValue(),
		&descriptorpb.FieldDescriptorProto{Name: proto.String("id"), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()},
	} {
		t.Run(string(src.ProtoReflect().Descriptor().Name()), func(t *testing.T) {
			prefix := make([]byte, 2, 2+proto.Size(src))
			copy(prefix, "WG")
			wire, err := c.MarshalAppend(prefix, src)
			if err != nil || string(wire[:2]) != "WG" || &wire[0] != &prefix[0] {
				t.Fatal("append", err)
			}
			got := src.ProtoReflect().New().Interface()
			if err := proto.Unmarshal(wire[2:], got); err != nil || !proto.Equal(got, src) {
				t.Fatal("official decode", err)
			}
			data, err := proto.Marshal(src)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) == 0 && len(wire) != 2 {
				t.Fatal("unexpected inner length prefix")
			}
			if err := c.Unmarshal(data, got); err != nil {
				t.Fatal(err)
			}
			clear(data)
			if !proto.Equal(got, src) || !bytes.Equal(got.ProtoReflect().GetUnknown(), src.ProtoReflect().GetUnknown()) {
				t.Fatal("message changed after input reuse")
			}
		})
	}
}

func TestProtobufErrors(t *testing.T) {
	c, _ := Lookup(Protobuf)
	var absent *wrapperspb.StringValue
	for _, v := range []any{nil, absent, 123, new(string)} {
		if _, err := c.MarshalAppend(nil, v); !errors.Is(err, ErrInvalidMessage) {
			t.Fatal(v, err)
		}
		if err := c.Unmarshal(nil, v); !errors.Is(err, ErrInvalidDestination) {
			t.Fatal(v, err)
		}
	}
	prefix := []byte("ok")
	if b, err := c.MarshalAppend(prefix, wrapperspb.String("\xff")); !errors.Is(err, ErrMarshal) || string(b) != "ok" {
		t.Fatal(b, err)
	}
	dst := wrapperspb.String("kept")
	if err := c.Unmarshal([]byte{10, 1, 'x', 0xff}, dst); !errors.Is(err, ErrUnmarshal) || dst.Value != "kept" {
		t.Fatal(dst, err)
	}
	if err := c.Unmarshal(nil, dst); err != nil || dst.Value != "" {
		t.Fatal(dst, err)
	}
}

type tagged struct {
	Name   string           `json:"name"`
	Fields map[string][]int `json:"fields"`
	Data   *json.RawMessage `json:"data"`
}

func TestJSONInterop(t *testing.T) {
	c, _ := Lookup(JSON)
	raw := json.RawMessage(`{"nested":true}`)
	src := tagged{strings.Repeat("文", 32<<10), map[string][]int{"x": {1, 2, 3}}, &raw}
	want, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.MarshalAppend([]byte("!"), src)
	if err != nil || b[0] != '!' || !bytes.Equal(b[1:], want) {
		t.Fatal("encode", err)
	}
	var std tagged
	if err := json.Unmarshal(b[1:], &std); err != nil || !reflect.DeepEqual(src, std) {
		t.Fatal("official decode", err)
	}
	var got tagged
	if err := c.Unmarshal(want, &got); err != nil {
		t.Fatal(err)
	}
	clear(want)
	if !reflect.DeepEqual(src, got) {
		t.Fatal("decoded result changed")
	}
	if err := c.Unmarshal([]byte(`{"other":42,"name":"ok"}`), &got); err != nil || got.Name != "ok" || got.Fields != nil || got.Data != nil {
		t.Fatal(got, err)
	}
	for _, b := range [][]byte{nil, []byte(`{"name":"bad","fields":false}`), []byte("{}{}")} {
		if err := c.Unmarshal(b, &got); !errors.Is(err, ErrUnmarshal) || got.Name != "ok" {
			t.Fatal(got, err)
		}
	}
	var syntax *json.SyntaxError
	if err := c.Unmarshal(nil, &got); !errors.As(err, &syntax) {
		t.Fatal("missing JSON error", err)
	}
	for _, v := range []any{nil, (*int)(nil), 1} {
		if err := c.Unmarshal(nil, v); !errors.Is(err, ErrInvalidDestination) {
			t.Fatal(err)
		}
	}
	if _, err := c.MarshalAppend(nil, make(chan int)); !errors.Is(err, ErrMarshal) {
		t.Fatal(err)
	}
	if b, err := c.MarshalAppend(nil, nil); err != nil || string(b) != "null" {
		t.Fatal(b, err)
	}
}

func TestRaw(t *testing.T) {
	c, _ := Lookup(Raw)
	for _, src := range [][]byte{nil, {}, {0, 255}, bytes.Repeat([]byte("x"), 1<<20)} {
		buf := make([]byte, 1, 1+len(src))
		wire, err := c.MarshalAppend(buf, src)
		if err != nil || &wire[0] != &buf[0] || !bytes.Equal(wire[1:], src) {
			t.Fatal("encode", err)
		}
		var got []byte
		if err := c.Unmarshal(wire[1:], &got); err != nil {
			t.Fatal(err)
		}
		clear(wire)
		if !bytes.Equal(got, src) {
			t.Fatal("raw result aliases input")
		}
	}
	if _, err := c.MarshalAppend(nil, "invalid"); !errors.Is(err, ErrInvalidMessage) {
		t.Fatal(err)
	}
	for _, v := range []any{nil, (*[]byte)(nil), []byte{}} {
		if err := c.Unmarshal(nil, v); !errors.Is(err, ErrInvalidDestination) {
			t.Fatal(err)
		}
	}
}

func TestConcurrentFrames(t *testing.T) {
	for _, tc := range []struct {
		kind   Type
		src    any
		newDst func() any
	}{
		{Protobuf, wrapperspb.String("hello"), func() any { return new(wrapperspb.StringValue) }},
		{JSON, "hello", func() any { return new(string) }},
		{Raw, []byte("hello"), func() any { return new([]byte) }},
	} {
		c, _ := Lookup(tc.kind)
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				body, err := c.MarshalAppend(nil, tc.src)
				if err != nil {
					t.Error(err)
					return
				}
				f := protocol.Frame{Header: protocol.Header{
					Magic: protocol.Magic, Version: protocol.Version, Type: protocol.Response,
					RequestID: uint64(i + 1), Flags: uint16(c.Type()),
				}, Body: body}
				wire, err := protocol.AppendFrame(nil, f, protocol.Limits{})
				if err != nil {
					t.Error(err)
					return
				}
				frame, n, err := protocol.ParseFrame(wire, protocol.Limits{})
				if err != nil || n != len(wire) {
					t.Error(n, err)
					return
				}
				decoder, err := Lookup(Type(frame.Header.Flags & protocol.CodecMask))
				if err != nil {
					t.Error(err)
					return
				}
				dst := tc.newDst()
				if err := decoder.Unmarshal(frame.Body, dst); err != nil {
					t.Error(err)
					return
				}
				clear(wire)
				if tc.kind == Protobuf {
					if !proto.Equal(tc.src.(proto.Message), dst.(proto.Message)) {
						t.Error("protobuf mismatch")
					}
				} else if !reflect.DeepEqual(tc.src, reflect.ValueOf(dst).Elem().Interface()) {
					t.Error("payload mismatch")
				}
			})
		}
		wg.Wait()
	}
}
