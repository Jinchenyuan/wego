package scheduler

import (
	"errors"
	"fmt"
)

// Use errors.Is to match errors returned by the service and custom stores.
var (
	ErrStatsUnsupported   = errors.New("scheduler: store does not support statistics")
	ErrMiddlewarePanic    = errors.New("scheduler: middleware panic")
	ErrProducerOnly       = errors.New("scheduler: producer-only service cannot register handlers")
	ErrRuntimeStarted     = errors.New("scheduler: runtime already started")
	ErrRuntimeNotStarted  = errors.New("scheduler: runtime not started")
	ErrRuntimeStopped     = errors.New("scheduler: runtime stopped")
	ErrRuntimeFailed      = errors.New("scheduler: runtime failed")
	ErrHandlerPanic       = errors.New("scheduler: handler panic")
	ErrStoreClosed        = errors.New("scheduler: store closed")
	ErrStoreFull          = errors.New("scheduler: store capacity reached")
	ErrInvalidLease       = errors.New("scheduler: invalid lease duration")
	ErrStoreRequired      = errors.New("scheduler: store required")
	ErrInvalidOption      = errors.New("scheduler: invalid option")
	ErrInvalidTask        = errors.New("scheduler: invalid task")
	ErrInvalidRetryPolicy = errors.New("scheduler: invalid retry policy")
	ErrInvalidList        = errors.New("scheduler: invalid list options")
	ErrInvalidClaim       = errors.New("scheduler: invalid claim request")
	ErrInvalidStoreResult = errors.New("scheduler: invalid store result")
	ErrHandlerRequired    = errors.New("scheduler: handler required")
	ErrDuplicateHandler   = errors.New("scheduler: duplicate handler")
	ErrAlreadyExists      = errors.New("scheduler: task already exists")
	ErrNotFound           = errors.New("scheduler: task not found")
	ErrStateConflict      = errors.New("scheduler: task state conflict")
	ErrLeaseLost          = errors.New("scheduler: lease expired or ownership lost")
	ErrAlreadySettled     = errors.New("scheduler: lease already settled")
)

// RuntimeError describes a runtime operation without recording payloads or headers.
type RuntimeError struct {
	Operation string
	WorkerID  string
	Namespace string
	TaskID    string
	Type      string
	Attempt   int
	Err       error
}

func (e RuntimeError) Error() string {
	return fmt.Sprintf("scheduler: %s worker=%q namespace=%q task=%q type=%q attempt=%d: %v",
		e.Operation, e.WorkerID, e.Namespace, e.TaskID, e.Type, e.Attempt, e.Err)
}

func (e RuntimeError) Unwrap() error { return e.Err }
