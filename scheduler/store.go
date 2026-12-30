package scheduler

import (
	"context"
	"strings"
	"time"
)

// Store is safe for concurrent use. The application owns its lifetime.
// Implementations must honor cancellation and isolate every operation by
// namespace, including key uniqueness, cursors and recovery of expired work.
type Store interface {
	TaskStore
	ClaimStore
}

// TaskStore manages tasks by namespace and key. Implementations must check
// state and apply each mutation atomically. Unknown keys return ErrNotFound.
// Reads return stable snapshots, never live references to mutable records.
type TaskStore interface {
	// Create inserts a fresh pending task with a unique ID and a resolved
	// retry policy supplied by Service.Schedule. The store sets
	// CreatedAt and UpdatedAt from its clock. Duplicate keys in the same
	// namespace return ErrAlreadyExists, including for terminal tasks.
	Create(ctx context.Context, task Task) (*Task, error)
	Get(ctx context.Context, namespace, key string) (*Task, error)
	// List applies every filter before pagination. Invalid cursors return ErrInvalidList.
	List(ctx context.Context, namespace string, opts ListOptions) (*ListResult, error)
	// Cancel accepts pending or failed tasks and is idempotent for canceled
	// tasks. Other states return ErrStateConflict.
	Cancel(ctx context.Context, namespace, key string) error
	// Reschedule accepts pending or failed tasks only, otherwise returning
	// ErrStateConflict. Restore pending, reset Attempt, FailureCount and
	// LastError, clear terminal times, and preserve ID and creation time.
	Reschedule(ctx context.Context, namespace, key string, runAt time.Time) error
}

// ClaimStore atomically acquires up to Limit due tasks for the requested
// namespace and types, ordered by RunAt then ID. An empty Types slice
// matches nothing. Use the store's clock for eligibility and lease expiry.
// Expired running tasks can be reclaimed even when Attempt has reached
// MaxAttempts. Reclamation does not count as a failure. Each claim enters
// running, increments Attempt and binds a new lease to this attempt, even
// when the same worker reclaims the task.
type ClaimStore interface {
	ClaimDue(ctx context.Context, request ClaimRequest) ([]Claim, error)
}

// ClaimRequest restricts a claim to the worker's registered task types.
type ClaimRequest struct {
	Namespace     string
	Types         []string
	WorkerID      string
	Limit         int
	LeaseDuration time.Duration
}

// Validate checks a request before a store attempts to claim tasks.
// Names must be trimmed, as supplied by Service.
func (r ClaimRequest) Validate() error {
	if r.Namespace == "" || strings.TrimSpace(r.Namespace) != r.Namespace ||
		r.WorkerID == "" || strings.TrimSpace(r.WorkerID) != r.WorkerID ||
		r.Limit <= 0 || r.LeaseDuration <= 0 {
		return ErrInvalidClaim
	}
	for _, typ := range r.Types {
		if typ == "" || strings.TrimSpace(typ) != typ {
			return ErrInvalidClaim
		}
	}
	return nil
}

// Claim keeps the store's ownership handle separate from the handler's task.
type Claim struct {
	Task  Task
	Lease Lease
}

// HealthChecker is an optional Store extension for checking connectivity.
type HealthChecker interface {
	Ping(context.Context) error
}
