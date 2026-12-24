package rpcexample

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type echoService struct{}

func (echoService) Ping(context.Context) error { return nil }
func (echoService) Join(ctx context.Context, left, right string) (string, error) {
	if left == "private" {
		return "partial", errors.New("private details")
	}
	if left == "metadata" {
		return rpc.Metadata(ctx)["tenant"], nil
	}
	return left + right, nil
}
func (echoService) Message(_ context.Context, m *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	if m.Value == "error" {
		return nil, fmt.Errorf("private details: %w", rpc.NewError("invalid", "invalid input"))
	}
	return m, nil
}
func (echoService) Bytes(_ context.Context, data []byte) ([]byte, error) {
	switch string(data) {
	case "private":
		return nil, errors.New("private details")
	case "oversize":
		return nil, rpc.NewError("bad", strings.Repeat("x", 9000))
	case "panic":
		panic("private details")
	case "error":
		return nil, rpc.NewError("internal", "explicit public message")
	}
	return data, nil
}

func ExampleNewEchoRPC() {
	ctx := context.Background()
	server := direct.NewMuxServer()
	if err := RegisterEchoRPC(server, echoService{}); err != nil {
		panic(err)
	}
	if err := server.Start(ctx, "127.0.0.1:0"); err != nil {
		panic(err)
	}
	defer server.Stop(ctx)

	pool, err := direct.DialPool(ctx, server.Addr().String())
	if err != nil {
		panic(err)
	}
	defer pool.Close()
	echo, err := NewEchoRPC(pool, rpc.WithTimeout(time.Second))
	if err != nil {
		panic(err)
	}
	reply, err := echo.Message(ctx, wrapperspb.String("hello"))
	if err != nil {
		panic(err)
	}
	fmt.Println(reply.Value)
	// Output: hello
}

func exercise(t *testing.T, c rpc.Client) {
	t.Helper()
	ctx := t.Context()
	fields := map[string]string{"tenant": "orders"}
	opts := []rpc.CallOption{rpc.WithMetadata(fields), rpc.WithCodec(codec.Raw)}
	e, err := NewEchoRPC(c, opts...)
	if err != nil {
		t.Fatal(err)
	}
	// The proxy owns its binding and the contract always selects the codec.
	fields["tenant"] = "other"
	opts[0] = rpc.WithMetadata(nil)
	if got, err := e.Join(ctx, "metadata", ""); err != nil || got != "orders" {
		t.Fatal(got, err)
	}
	if err := e.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := e.Join(ctx, "a", "b"); err != nil || got != "ab" {
		t.Fatal(got, err)
	}
	var public *rpc.Error
	if got, err := e.Join(ctx, "private", ""); got != "" || !errors.As(err, &public) || public.Code != "internal" || strings.Contains(err.Error(), "private") {
		t.Fatal(got, err)
	}
	msg := wrapperspb.String("订单")
	msg.ProtoReflect().SetUnknown([]byte{0xa0, 6, 42})
	if got, err := e.Message(ctx, msg); err != nil || !proto.Equal(msg, got) {
		t.Fatal(got, err)
	}
	if got, err := e.Message(ctx, nil); got != nil || !errors.Is(err, codec.ErrInvalidMessage) {
		t.Fatal(got, err)
	}
	if got, err := e.Message(ctx, wrapperspb.String("error")); got != nil || !errors.As(err, &public) || public.Code != "invalid" || public.Message != "invalid input" {
		t.Fatal(got, err)
	}
	if got, err := e.Bytes(ctx, []byte("private")); got != nil || !errors.As(err, &public) || public.Message != "remote method failed" {
		t.Fatal(got, err)
	}
	if got, err := e.Bytes(ctx, []byte("error")); got != nil || !errors.As(err, &public) || public.Message != "explicit public message" {
		t.Fatal(got, err)
	}
	for _, input := range []string{"oversize", "panic"} {
		var framework *direct.Error
		if got, err := e.Bytes(ctx, []byte(input)); got != nil || !errors.As(err, &framework) || framework.Code != "internal" || framework.Message != "" {
			t.Fatal(got, err)
		}
	}
	for _, data := range [][]byte{nil, {0, 1, 255}, bytes.Repeat([]byte{42}, 1<<20)} {
		if got, err := e.Bytes(ctx, data); err != nil || !bytes.Equal(got, data) {
			t.Fatal(len(got), err)
		}
	}
	// Direct callers can still send the unwrapped binary message.
	out := new(wrapperspb.StringValue)
	if err := c.Call(ctx, "echo", "EchoHandler.Message", msg, out, rpc.WithCodec(codec.Protobuf)); err != nil || !proto.Equal(msg, out) {
		t.Fatal(out, err)
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			input := fmt.Sprint(i)
			got, err := e.Join(ctx, input, "!")
			if err != nil || got != input+"!" {
				t.Errorf("Join %d: %s, %v", i, got, err)
			}
		})
	}
	wg.Wait()
}

func TestGeneratedTransports(t *testing.T) {
	for _, name := range []string{"serial", "mux"} {
		t.Run(name, func(t *testing.T) {
			s := direct.NewServer()
			if name == "mux" {
				s = direct.NewMuxServer()
			}
			if err := RegisterEchoRPC(s, echoService{}); err != nil {
				t.Fatal(err)
			}
			if err := RegisterEchoRPC(s, echoService{}); !errors.Is(err, rpc.ErrRegistration) {
				t.Fatal(err)
			}
			if err := s.Start(t.Context(), "127.0.0.1:0"); err != nil {
				t.Fatal(err)
			}
			defer s.Stop(context.Background())
			if err := RegisterEchoRPC(s, echoService{}); !errors.Is(err, direct.ErrStarted) {
				t.Fatal(err)
			}
			if name == "mux" {
				p, err := direct.DialPool(t.Context(), s.Addr().String(), direct.WithPoolSize(1))
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				exercise(t, p)
				if p.Stats().Dials != 1 {
					t.Fatal(p.Stats())
				}
			} else {
				c, err := direct.Dial(t.Context(), s.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				exercise(t, c)
			}
		})
	}
}

type spy func(context.Context, string, string, any, any, ...rpc.CallOption) error

func (f spy) Call(ctx context.Context, service, method string, q, r any, opts ...rpc.CallOption) error {
	return f(ctx, service, method, q, r, opts...)
}

func TestGeneratedBinding(t *testing.T) {
	var badClient *direct.Pool
	if _, err := NewEchoRPC(badClient); err != rpc.ErrInvalidClient {
		t.Fatal(err)
	}
	var badServer *direct.Server
	if err := RegisterEchoRPC(badServer, echoService{}); err != rpc.ErrInvalidHandler {
		t.Fatal(err)
	}
	var badService *echoService
	if err := RegisterEchoRPC(direct.NewServer(), badService); err != rpc.ErrInvalidHandler {
		t.Fatal(err)
	}
	calls := 0
	lost := errors.New("lost connection")
	c := spy(func(ctx context.Context, service, method string, q, r any, opts ...rpc.CallOption) error {
		calls++
		var o rpc.CallOptions
		for _, opt := range opts {
			opt(&o)
		}
		if service != "echo" || method != "EchoHandler.Message" || ctx != t.Context() || o.Timeout != time.Second || o.Codec != codec.Protobuf || q.(*wrapperspb.StringValue).Value != "hello" {
			t.Fatal(service, method, o)
		}
		r.(*wrapperspb.StringValue).Value = "partial"
		return lost
	})
	proxy, err := NewEchoRPC(c, rpc.WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := proxy.Message(t.Context(), wrapperspb.String("hello")); got != nil || err != lost {
		t.Fatal(got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := proxy.Ping(ctx); err != context.Canceled || calls != 1 {
		t.Fatal(calls, err)
	}
}

func TestContractRegistrationIsAtomic(t *testing.T) {
	s := direct.NewServer()
	method := func(name string) rpc.Method {
		return rpc.NewMethod(name, codec.JSON, func(_ context.Context, n *int) (*int, error) { return n, nil })
	}
	if err := s.RegisterRPC("echo", method("EchoHandler.Bytes")); err != nil {
		t.Fatal(err)
	}
	if err := RegisterEchoRPC(s, echoService{}); !errors.Is(err, rpc.ErrRegistration) {
		t.Fatal(err)
	}
	if err := s.RegisterRPC("echo", method("EchoHandler.Ping")); err != nil {
		t.Fatal("partial registration", err)
	}
	for _, batch := range [][]rpc.Method{nil, {method("m"), {}}, {method("m"), method("m")}} {
		if err := s.RegisterRPC("echo", batch...); err != rpc.ErrRegistration {
			t.Fatal(err)
		}
	}
	if err := s.RegisterRPC("echo", method("m")); err != nil {
		t.Fatal(err)
	}
}
