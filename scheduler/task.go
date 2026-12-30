package scheduler

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// Status describes the persisted state of a task.
type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

// Valid reports whether s is a known task state.
func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusRunning, StatusSucceeded, StatusFailed, StatusCanceled:
		return true
	}
	return false
}

// CanReschedule reports whether a new run time can be assigned.
func (s Status) CanReschedule() bool {
	return s == StatusPending || s == StatusFailed
}

// CanCancel includes a repeated cancellation, which must be a no-op.
func (s Status) CanCancel() bool {
	return s == StatusCanceled || s == StatusPending || s == StatusFailed
}

// TaskSpec describes a one-shot task. Key is unique in the service namespace.
// Type selects a handler. Payload is opaque and may contain arbitrary bytes.
type TaskSpec struct {
	Key     string
	Type    string
	Payload []byte
	Headers map[string]string
	RunAt   time.Time
	Retry   RetryPolicy
}

// Task is a snapshot. ID stays stable across retries and reschedules.
// Attempt counts claims, excluding released work. FailureCount counts only
// confirmed failures (Retry or Fail). Lease expiry leaves it unchanged.
// Unset timestamps have the zero value. RunAt is the next execution time.
type Task struct {
	ID           string
	Namespace    string
	Key          string
	Type         string
	Payload      []byte
	Headers      map[string]string
	RunAt        time.Time
	Status       Status
	Attempt      int
	FailureCount int
	Retry        RetryPolicy
	LastError    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	CompletedAt  time.Time
	CanceledAt   time.Time
}

// Clone returns a snapshot with independent payload, headers and retry delays.
func (t Task) Clone() Task {
	t.Payload = slices.Clone(t.Payload)
	t.Headers = maps.Clone(t.Headers)
	t.Retry = t.Retry.clone()
	return t
}

// ListOptions selects tasks in ascending (RunAt, ID) order. The time bounds
// are inclusive. Empty filters match all tasks. Reuse filters with the
// opaque cursor returned by the preceding page.
type ListOptions struct {
	Type     string
	Statuses []Status
	RunFrom  time.Time
	RunTo    time.Time
	Limit    int
	Cursor   string
}

// ListResult contains a page. An empty NextCursor indicates the last page.
type ListResult struct {
	Items      []Task
	NextCursor string
}

// Prepare validates filters and returns an independent copy with a bounded
// page size. Stores can use this for callers that bypass Service.List.
func (o ListOptions) Prepare() (ListOptions, error) {
	o.Type = strings.TrimSpace(o.Type)
	if o.Limit < 0 || (!o.RunFrom.IsZero() && !o.RunTo.IsZero() && o.RunFrom.After(o.RunTo)) {
		return ListOptions{}, ErrInvalidList
	}
	if o.Limit == 0 {
		o.Limit = 50
	}
	o.Limit = min(o.Limit, 200)
	for _, status := range o.Statuses {
		if !status.Valid() {
			return ListOptions{}, ErrInvalidList
		}
	}
	o.Statuses = slices.Clone(o.Statuses)
	return o, nil
}
