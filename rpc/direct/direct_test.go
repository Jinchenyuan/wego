package direct

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const loopback = "127.0.0.1:0"

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, s *Server, opts ...Option) *Client {
	t.Helper()
	must(t, s.Start(t.Context(), loopback))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		must(t, s.Stop(ctx))
	})
	c, err := Dial(t.Context(), s.Addr().String(), opts...)
	must(t, err)
	t.Cleanup(func() { must(t, c.Close()) })
	return c
}

func echo[T any](_ context.Context, x *T) (*T, error) { return x, nil }

func checkCode(t *testing.T, err error, want string) {
	t.Helper()
	var remote *Error
	if !errors.As(err, &remote) || remote.Code != want || remote.Message != "" {
		t.Fatalf("got %v, want %s", err, want)
	}
}

func TestDirectCodecs(t *testing.T) {
	s := NewServer()
	must(t, Register(s, "a", "raw", codec.Raw, echo[[]byte]))
	must(t, Register(s, "a", "empty", codec.Protobuf, echo[emptypb.Empty]))
	must(t, Register(s, "a", "nested", codec.Protobuf, echo[structpb.Struct]))
	must(t, Register(s, "a", "pb", codec.Protobuf, echo[wrapperspb.BytesValue]))
	c := start(t, s)
	var previous []byte
	for _, n := range []int{0, 64 << 10, 1 << 20, 8 << 20} {
		input := bytes.Repeat([]byte{byte(n >> 16)}, n)
		var output []byte
		must(t, c.Call(t.Context(), "a", "raw", input, &output, rpc.WithCodec(codec.Raw)))
		if !bytes.Equal(input, output) || len(previous) > 0 && previous[0] != byte(len(previous)>>16) {
			t.Fatal(n)
		}
		previous = output
	}
	pb := rpc.WithCodec(codec.Protobuf)
	must(t, c.Call(t.Context(), "a", "empty", new(emptypb.Empty), new(emptypb.Empty), pb))
	obj, err := structpb.NewStruct(map[string]any{"a": []any{true, "中文", nil, map[string]any{"id": 1}}})
	must(t, err)
	obj.ProtoReflect().SetUnknown([]byte{0xa0, 6, 42})
	out := new(structpb.Struct)
	must(t, c.Call(t.Context(), "a", "nested", obj, out, pb))
	if !proto.Equal(obj, out) {
		t.Fatal(out)
	}
	large := wrapperspb.Bytes(bytes.Repeat([]byte{5}, 1<<20))
	got := new(wrapperspb.BytesValue)
	must(t, c.Call(t.Context(), "a", "pb", large, got, pb))
	if !proto.Equal(large, got) {
		t.Fatal("protobuf mismatch")
	}
}

func TestRegistrationAndErrors(t *testing.T) {
	s := NewServer(WithLimits(0, 64))
	for _, name := range []string{"", "\xff", strings.Repeat("x", 8193)} {
		if !errors.Is(Register(s, "a", name, codec.JSON, echo[int]), ErrRegistration) {
			t.Fatal(name)
		}
	}
	for _, enc := range []codec.Type{codec.Protobuf, codec.Raw, codec.None} {
		if Register(s, "a", "bad", enc, echo[int]) == nil {
			t.Fatal(enc)
		}
	}
	must(t, Register(s, "a", "echo", codec.JSON, echo[int]))
	if Register(s, "a", "echo", codec.JSON, echo[int]) != ErrRegistration {
		t.Fatal("duplicate")
	}
	must(t, Register(s, "a", "problem", codec.JSON, func(ctx context.Context, n *int) (*string, error) {
		switch *n {
		case 1:
			panic("secret")
		case 2:
			return nil, errors.New("secret")
		case 3:
			return nil, nil
		}
		str := strings.Repeat("x", 65)
		return &str, nil
	}))
	c := start(t, s, WithLimits(128, 64))
	if Register(s, "a", "new", codec.JSON, echo[int]) != ErrStarted {
		t.Fatal("late")
	}
	var v int
	call := func(s, m string, input any, opts ...rpc.CallOption) error {
		return c.Call(t.Context(), s, m, input, &v, opts...)
	}
	checkCode(t, call("b", "echo", 1), "service_not_found")
	checkCode(t, call("a", "missing", 1), "method_not_found")
	checkCode(t, call("a", "echo", []byte{}, rpc.WithCodec(codec.Raw)), "unsupported_codec")
	checkCode(t, call("a", "echo", "str"), "invalid_argument")
	for i := 1; i <= 3; i++ {
		checkCode(t, call("a", "problem", i), "internal")
	}
	checkCode(t, call("a", "problem", 4), "resource_exhausted")
	for _, tc := range []struct{ err, want error }{
		{call("a", "echo", 1, rpc.WithMetadata(map[string]string{"service": "x"})), rpc.ErrInvalidMetadata},
		{call("a", "echo", 1, rpc.WithMetadata(map[string]string{"k": strings.Repeat("v", 120)})), rpc.ErrMetadataTooLarge},
		{call("a", "echo", strings.Repeat("x", 64)), rpc.ErrBodyTooLarge},
		{call("a", "echo", 1, rpc.WithCodec(codec.Type(45))), codec.ErrUnsupportedCodec},
	} {
		if !errors.Is(tc.err, tc.want) {
			t.Fatal(tc)
		}
	}
	if v != 0 {
		t.Fatal("response modified on failure")
	}
	must(t, call("a", "echo", 13))
	if v != 13 || c.id != 9 {
		t.Fatal(v, c.id)
	}
}

func TestMetadata(t *testing.T) {
	s := NewServer()
	var fields = map[string]string{"tenant": strings.Repeat("x", 5000)}
	opt := rpc.WithMetadata(fields)
	fields["tenant"] = "new"
	must(t, Register(s, "svc", "m", codec.JSON, func(ctx context.Context, q *int) (*int, error) {
		md := Metadata(ctx)
		md["tenant"] = "overwrite"
		original := Metadata(ctx)
		d, ok := ctx.Deadline()
		if !ok || time.Until(d) > 2*time.Second || len(original) != 1 || len(original["tenant"]) != 5000 {
			return nil, errors.New("wrong context")
		}
		return q, nil
	}))
	c := start(t, s)
	must(t, c.Call(t.Context(), "svc", "m", 1, new(int), opt, rpc.WithTimeout(time.Second)))
}

func TestShareClient(t *testing.T) {
	s := NewServer()
	must(t, Register(s, "a", "echo", codec.JSON, echo[int]))
	c := start(t, s)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			var got int
			if err := c.Call(t.Context(), "a", "echo", i, &got); err != nil || got != i {
				t.Errorf("echo %d: %d, %v", i, got, err)
			}
		})
	}
	wg.Wait()
	if c.id != 32 {
		t.Fatal(c.id)
	}
	must(t, c.Close())
	if err := c.Call(t.Context(), "a", "echo", 1, new(int)); err != ErrClosed {
		t.Fatal(err)
	}
}

func TestBadResponses(t *testing.T) {
	for _, kind := range []string{"id", "codec", "type", "truncated", "json"} {
		t.Run(kind, func(t *testing.T) {
			ln, err := net.Listen("tcp", loopback)
			must(t, err)
			defer ln.Close()
			c, err := Dial(t.Context(), ln.Addr().String())
			must(t, err)
			defer c.Close()
			peer, err := ln.Accept()
			must(t, err)
			defer peer.Close()
			must(t, peer.SetDeadline(time.Now().Add(2*time.Second)))
			done := make(chan error, 1)
			go func() {
				var limits protocol.Limits
				for i := 1; i <= 2; i++ {
					req, err := protocol.ReadFrame(peer, nil, limits)
					if err != nil || req.Header.RequestID != uint64(i) || req.Header.Timeout == 0 {
						done <- fmt.Errorf("header %+v, %v", req.Header, err)
						return
					}
					h := req.Header
					h.Type, h.Timeout = protocol.Response, 0
					f := protocol.Frame{Header: h, Body: []byte("2")}
					if i == 1 {
						switch kind {
						case "id":
							f.Header.RequestID++
						case "codec":
							f.Header.Flags = protocol.CodecRaw
						case "type":
							f.Header.Type = protocol.Request
							f.Metadata = req.Metadata
						case "truncated":
							_, err = peer.Write([]byte{1})
							peer.Close()
							done <- err
							return
						case "json":
							f.Body = []byte("2x")
						}
					}
					err = protocol.WriteFrame(peer, f, limits)
					if kind != "json" || i == 2 || err != nil {
						done <- err
						return
					}
				}
			}()
			got := 1
			call := func() error { return c.Call(t.Context(), "a", "b", 1, &got) }
			if err := call(); err == nil || got != 1 {
				t.Fatal(err, got)
			}
			err = call()
			if kind == "json" {
				if err != nil || got != 2 {
					t.Fatal(err, got)
				}
			} else if err != ErrClosed {
				t.Fatal(err)
			}
			if err := <-done; err != nil && (kind == "json" || kind == "truncated") {
				t.Fatal(err)
			}
		})
	}
}
