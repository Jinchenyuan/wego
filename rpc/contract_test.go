package rpc_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
)

func TestTypedMethod(t *testing.T) {
	m := rpc.NewMethod("Add", codec.JSON, func(_ context.Context, n *int) (*int, error) {
		out := *n + 1
		return &out, nil
	})
	if err := m.Validate(); err != nil || m.Name() != "Add" || m.Codec().Type() != codec.JSON {
		t.Fatal(m.Name(), err)
	}
	req := m.NewRequest()
	if err := m.Codec().Unmarshal([]byte("42"), req); err != nil {
		t.Fatal(err)
	}
	got, err := m.Invoke(t.Context(), req)
	if err != nil || *got.(*int) != 43 {
		t.Fatal(got, err)
	}
	for _, bad := range []any{nil, (*int)(nil), "wrong type"} {
		if _, err := m.Invoke(t.Context(), bad); !errors.Is(err, codec.ErrInvalidMessage) {
			t.Fatal(err)
		}
	}
	if err := rpc.NewMethod[int, int]("bad", codec.JSON, nil).Validate(); err != rpc.ErrRegistration {
		t.Fatal(err)
	}
}
