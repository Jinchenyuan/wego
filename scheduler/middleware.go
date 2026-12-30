package scheduler

import (
	"context"
	"fmt"
	"time"
)

// OperationInfo describes a validated schedule or one execution attempt.
// Schedule middleware can inject Headers before storage. Execute middleware
// receives a separate copy. Do not retain Headers after returning.
type OperationInfo struct {
	Operation, Service, Namespace, TaskType, TaskID string
	Attempt, FailureCount                           int
	RunAt                                           time.Time
	Headers                                         map[string]string
}

func (o *options) info(op string, t *Task, headers map[string]string) OperationInfo {
	return OperationInfo{Operation: op, Service: o.name, Namespace: o.namespace, TaskType: t.Type, TaskID: t.ID,
		Attempt: t.Attempt, FailureCount: t.FailureCount, RunAt: t.RunAt, Headers: headers}
}

// Result describes the whole operation, including any attempted settlement.
// Err combines processing and settlement errors. HandlerErr includes a
// rejection by execute middleware. An empty Settlement means none was tried.
type Result struct {
	Err, HandlerErr, SettlementErr error
	Settlement                     string // complete, retry or fail
	Duration, HandlerDuration      time.Duration
}

// Finish runs in reverse middleware order, even after a rejection.
type Finish func(Result)

// Middleware returns a context derived from ctx, an optional completion hook
// and an optional rejection. Hooks must be safe for concurrent operations.
type Middleware func(ctx context.Context, info OperationInfo) (context.Context, Finish, error)

type operation struct {
	info            OperationInfo
	inline          [2]Finish
	extra           []Finish
	count           int
	start           time.Time
	handlerDuration time.Duration
}

func (op *operation) enter(ctx context.Context, chain []Middleware) (next context.Context, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: %v", ErrMiddlewarePanic, v)
		}
	}()
	if len(chain) > len(op.inline) {
		op.extra = make([]Finish, 0, len(chain)-len(op.inline))
	}
	for _, middleware := range chain {
		var hook Finish
		ctx, hook, err = middleware(ctx, op.info)
		if hook != nil {
			if op.count < len(op.inline) {
				op.inline[op.count] = hook
			} else {
				op.extra = append(op.extra, hook)
			}
			op.count++
		}
		if err != nil {
			return nil, err
		}
		if ctx == nil {
			return nil, fmt.Errorf("%w: middleware returned nil context", ErrInvalidOption)
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

func (op *operation) finish(o *options, result Result) {
	for i := op.count - 1; i >= 0; i-- {
		var hook Finish
		if i < len(op.inline) {
			hook = op.inline[i]
		} else {
			hook = op.extra[i-len(op.inline)]
		}
		if err := invokeFinish(hook, result); err != nil {
			info := op.info
			o.report(&RuntimeError{Operation: "finish", Namespace: info.Namespace, WorkerID: o.workerID,
				Type: info.TaskType, TaskID: info.TaskID, Attempt: info.Attempt, Err: err})
		}
	}
}

func invokeFinish(hook Finish, result Result) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: %v", ErrMiddlewarePanic, v)
		}
	}()
	hook(result)
	return nil
}
