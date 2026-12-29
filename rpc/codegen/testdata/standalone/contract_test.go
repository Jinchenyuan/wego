package standalone

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/direct"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type service struct{}

func (service) Text(_ context.Context, s string) (string, error) { return s, nil }
func (service) Message(_ context.Context, m *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	return m, nil
}
func (service) Bytes(_ context.Context, b []byte) ([]byte, error) { return b, nil }

func TestRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := direct.NewMuxServer()
	if err := RegisterEchoRPC(s, service{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	pool, err := direct.DialPool(ctx, s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	client, err := NewEchoRPC(pool)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := client.Text(ctx, "hello"); err != nil || got != "hello" {
		t.Fatal(got, err)
	}
	if got, err := client.Message(ctx, wrapperspb.String("world")); err != nil || got.GetValue() != "world" {
		t.Fatal(got, err)
	}
	raw := []byte{0, 255}
	if got, err := client.Bytes(ctx, raw); err != nil || !bytes.Equal(got, raw) {
		t.Fatal(got, err)
	}
}
