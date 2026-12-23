package micro

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go-micro.dev/v5/client"
	"go-micro.dev/v5/codec"
)

type pausedValue struct {
	started chan struct{}
	resume  chan struct{}
}

func (v *pausedValue) MarshalJSON() ([]byte, error) {
	close(v.started)
	<-v.resume
	return []byte("123"), nil
}

type asyncEncoder struct {
	client.Client
	encoded chan error
}

func (c asyncEncoder) Call(ctx context.Context, req client.Request, _ any, _ ...client.CallOption) error {
	go func() {
		enc := newRPCJSONCodec(new(jsonFrame))
		c.encoded <- enc.Write(&codec.Message{}, req.Body())
	}()
	<-ctx.Done()
	return ctx.Err()
}

func TestRPCJSONCancelWhileEncoding(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	v := &pausedValue{make(chan struct{}), make(chan struct{})}
	req := client.NewRequest("svc", "Orders.Save", v, client.WithContentType("application/json"))
	encoded, done := make(chan error, 1), make(chan error, 1)
	c := rpcClient{Client: asyncEncoder{encoded: encoded}}
	go func() { done <- c.Call(ctx, req, nil) }()
	<-v.started
	cancel()

	select {
	case <-done:
		close(v.resume)
		t.Fatal("returned while the encoder was reading caller data")
	case <-time.After(10 * time.Millisecond):
	}
	close(v.resume)
	if err := <-encoded; !errors.Is(err, context.Canceled) {
		t.Fatalf("codec should abort send, got %v", err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestRPCJSONRelease(t *testing.T) {
	r := &rpcJSONRequest{ctx: t.Context(), value: map[string]string{"k": "v"}}
	if data, err := json.Marshal(r); err != nil || string(data) != `{"k":"v"}` {
		t.Fatalf("JSON fallback: %q %v", data, err)
	}
	r.release()
	if _, err := json.Marshal(r); !errors.Is(err, context.Canceled) {
		t.Fatalf("late read: %v", err)
	}
}
