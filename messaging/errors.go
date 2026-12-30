package messaging

import (
	"errors"
	"fmt"
	"reflect"
)

var (
	ErrStreamRequired        = errors.New("messaging: stream required")
	ErrInvalidOption         = errors.New("messaging: invalid option")
	ErrInvalidMessage        = errors.New("messaging: invalid message")
	ErrMessageIDMismatch     = errors.New("messaging: stream returned a different message ID")
	ErrInvalidTopic          = errors.New("messaging: invalid topic")
	ErrInvalidDeliveryMode   = errors.New("messaging: invalid delivery mode")
	ErrUnsupportedCapability = errors.New("messaging: unsupported capability")
	ErrInvalidSubscription   = errors.New("messaging: invalid subscription")
	ErrDuplicateSubscription = errors.New("messaging: duplicate subscription")
	ErrHandlerRequired       = errors.New("messaging: handler required")
	ErrInvalidRetryPolicy    = errors.New("messaging: invalid retry policy")
	ErrInvalidConsumer       = errors.New("messaging: invalid consumer")
	ErrInvalidDelivery       = errors.New("messaging: invalid delivery")
	ErrInvalidReceiveLimit   = errors.New("messaging: receive limit must be positive")
	ErrConsumerClosed        = errors.New("messaging: consumer closed")
	ErrStreamClosed          = errors.New("messaging: stream closed")
	ErrStreamFull            = errors.New("messaging: stream full")
	ErrRuntimeStarted        = errors.New("messaging: runtime already started")
	ErrRuntimeFailed         = errors.New("messaging consumer runtime failed")
	ErrRuntimeStopped        = errors.New("messaging: runtime stopped")
	ErrRuntimeNotStarted     = errors.New("messaging: runtime not started")
	ErrMiddlewarePanic       = errors.New("messaging: middleware panic")
	ErrGroupNotFound         = errors.New("messaging: group not found")
	ErrHandlerPanic          = errors.New("messaging: handler panic")

	// ErrAlreadySettled indicates that a terminal operation already succeeded.
	ErrAlreadySettled = errors.New("messaging: delivery already settled")
	// ErrStaleDelivery indicates that the caller no longer owns the delivery.
	ErrStaleDelivery = errors.New("messaging: delivery ownership lost")
)

// RuntimeError identifies the operation and, when available, the delivery
// involved in a failure. It deliberately omits payloads and headers.
type RuntimeError struct {
	Operation string
	Topic     string
	Group     string
	Consumer  string
	MessageID string
	Attempt   int
	Err       error
}

func (e RuntimeError) Error() string {
	return fmt.Sprintf("messaging: %s topic=%q group=%q consumer=%q message=%q attempt=%d: %v",
		e.Operation, e.Topic, e.Group, e.Consumer, e.MessageID, e.Attempt, e.Err)
}

func (e RuntimeError) Unwrap() error { return e.Err }

// Implementations can include a nil pointer or a nil HandlerFunc.
func isNil(v any) bool {
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.Interface:
		return rv.IsNil()
	}
	return false
}
