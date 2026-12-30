package messaging

import (
	"context"
	"fmt"
	"time"
)

// OperationInfo describes a validated publish or one consumption attempt.
// Publish hooks may inject fields into Headers before returning. Consume hooks
// get a private copy. Never retain the map after the middleware returns.
type OperationInfo struct {
	Operation, Service, Topic, Group, Consumer, MessageID string
	Attempt                                               int
	PublishedAt                                           time.Time
	Headers                                               map[string]string
}

// Result describes the whole operation, including any attempted settlement.
// Err combines processing and settlement errors. HandlerErr includes a
// rejection by consume middleware. An empty Settlement means none was tried.
type Result struct {
	Err, HandlerErr, SettlementErr error
	Settlement                     string // ack, retry or dead_letter
	Duration, HandlerDuration      time.Duration
}

// Finish runs in reverse middleware order, even after a rejection.
type Finish func(Result)

// Middleware returns a context derived from ctx, an optional completion hook
// and an optional rejection. Hooks must be safe for concurrent operations.
type Middleware func(ctx context.Context, info OperationInfo) (context.Context, Finish, error)

type operation struct {
	info   OperationInfo
	inline [2]Finish
	extra  []Finish
	count  int
	start  time.Time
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
			o.report(&RuntimeError{Operation: "finish", Topic: info.Topic, Group: info.Group,
				Consumer: info.Consumer, MessageID: info.MessageID, Attempt: info.Attempt, Err: err})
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
