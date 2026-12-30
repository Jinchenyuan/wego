// Package storeutil shares validation and page cursors between Scheduler stores.
package storeutil

import (
	"strings"

	"github.com/Jinchenyuan/wego/scheduler"
)

func ValidName(v string) bool { return v != "" && strings.TrimSpace(v) == v }

func ValidateNew(t scheduler.Task) error {
	if !ValidName(t.ID) || !ValidName(t.Namespace) || !ValidName(t.Key) || !ValidName(t.Type) ||
		t.RunAt.IsZero() || t.Status != scheduler.StatusPending || t.Attempt != 0 || t.FailureCount != 0 ||
		t.LastError != "" || !t.CompletedAt.IsZero() || !t.CanceledAt.IsZero() {
		return scheduler.ErrInvalidTask
	}
	return t.Retry.Validate()
}
