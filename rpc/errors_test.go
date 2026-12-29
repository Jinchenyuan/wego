package rpc_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Jinchenyuan/wego/rpc"
)

func TestFromError(t *testing.T) {
	if rpc.FromError(nil) != nil {
		t.Fatal("nil converted to an error")
	}
	public := rpc.NewError("invalid", "invalid id")
	if rpc.FromError(fmt.Errorf("wrapped: %w", public)) != public {
		t.Fatal("business error lost")
	}
	for err, code := range map[error]string{context.Canceled: "canceled", context.DeadlineExceeded: "deadline_exceeded", errors.New("private"): "internal"} {
		e := rpc.FromError(fmt.Errorf("wrapped: %w", err))
		if e.Code != code || e.Message == "private" {
			t.Fatalf("unexpected error: %v", e)
		}
	}
}
