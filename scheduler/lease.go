package scheduler

import (
	"context"
	"time"
)

// Lease belongs to one claim. A store must atomically verify the task,
// namespace, running state, unique claim token and unexpired lease before
// every change. Expired or superseded handles return ErrLeaseLost. Only one
// terminal operation can succeed, even under concurrent calls. Subsequent
// operations on a settled handle return ErrAlreadySettled.
//
// Repeated attempts retain ID, key, type, payload, headers and retry policy.
// Lease ownership protects task records. External effects require idempotency.
type Lease interface {
	// Extend keeps ownership for at least duration from the store's current
	// time without shortening the lease or changing Attempt. Nonpositive
	// durations return ErrInvalidLease.
	Extend(ctx context.Context, duration time.Duration) error
	// Complete marks the task succeeded and records completion time.
	Complete(ctx context.Context) error
	// Retry records a failure and restores pending at runAt. A zero runAt
	// returns ErrInvalidTask. The caller decides whether to retry or fail.
	Retry(ctx context.Context, runAt time.Time, reason string) error
	// Fail records a terminal failure and completion time. Both Retry and
	// Fail increment FailureCount.
	Fail(ctx context.Context, reason string) error
	// Release returns unstarted work to pending with its original RunAt.
	// Undo the unused attempt so shutdown does not consume the retry budget.
	Release(ctx context.Context) error
}
