package remote

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestFromError(t *testing.T) {
	if FromError(nil) != nil {
		t.Fatal("nil converted to an error")
	}
	public := NewError("invalid", "invalid id")
	if FromError(fmt.Errorf("wrapped: %w", public)) != public {
		t.Fatal("business error lost")
	}
	for err, code := range map[error]string{context.Canceled: "canceled", context.DeadlineExceeded: "deadline_exceeded", errors.New("private"): "internal"} {
		e := FromError(fmt.Errorf("wrapped: %w", err))
		if e.Code != code || e.Message == "private" {
			t.Fatalf("unexpected error: %v", e)
		}
	}
}
