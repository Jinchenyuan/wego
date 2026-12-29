package pubsub

import (
	"errors"
	"fmt"
	"reflect"
)

var (
	ErrStreamRequired        = errors.New("pubsub: stream required")
	ErrInvalidOption         = errors.New("pubsub: invalid option")
	ErrInvalidMessage        = errors.New("pubsub: invalid message")
	ErrMessageIDMismatch     = errors.New("pubsub: stream returned a different message ID")
	ErrInvalidTopic          = errors.New("pubsub: invalid topic")
	ErrInvalidDeliveryMode   = errors.New("pubsub: invalid delivery mode")
	ErrUnsupportedCapability = errors.New("pubsub: unsupported capability")
	ErrInvalidSubscription   = errors.New("pubsub: invalid subscription")
	ErrDuplicateSubscription = errors.New("pubsub: duplicate subscription")
	ErrHandlerRequired       = errors.New("pubsub: handler required")
	ErrInvalidRetryPolicy    = errors.New("pubsub: invalid retry policy")
	ErrInvalidConsumer       = errors.New("pubsub: invalid consumer")
	ErrInvalidDelivery       = errors.New("pubsub: invalid delivery")
	ErrInvalidReceiveLimit   = errors.New("pubsub: receive limit must be positive")
	ErrConsumerClosed        = errors.New("pubsub: consumer closed")
	ErrStreamClosed          = errors.New("pubsub: stream closed")
	ErrStreamFull            = errors.New("pubsub: stream full")
	ErrRuntimeStarted        = errors.New("pubsub: runtime already started")
	ErrRuntimeFailed         = errors.New("pubsub consumer runtime failed")
	ErrRuntimeStopped        = errors.New("pubsub: runtime stopped")
	ErrRuntimeNotStarted     = errors.New("pubsub: runtime not started")
	ErrMiddlewarePanic       = errors.New("pubsub: middleware panic")
	ErrGroupNotFound         = errors.New("pubsub: group not found")
	ErrHandlerPanic          = errors.New("pubsub: handler panic")

	// ErrAlreadySettled indicates that a terminal operation already succeeded.
	ErrAlreadySettled = errors.New("pubsub: delivery already settled")
	// ErrStaleDelivery indicates that the caller no longer owns the delivery.
	ErrStaleDelivery = errors.New("pubsub: delivery ownership lost")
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
	return fmt.Sprintf("pubsub: %s topic=%q group=%q consumer=%q message=%q attempt=%d: %v",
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
