package scheduler

import (
	"context"
	"maps"
	"slices"
	"strings"
)

// Handler processes a task snapshot. Handlers must tolerate duplicate attempts.
type Handler interface {
	Handle(context.Context, *Task) error
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(context.Context, *Task) error

func (f HandlerFunc) Handle(ctx context.Context, task *Task) error {
	return f(ctx, task)
}

// Handle registers one handler per case-sensitive task type. Registration is
// local to this service and does not contact the store.
func (s *Service) Handle(taskType string, handler Handler) error {
	if s.opts.producerOnly {
		return ErrProducerOnly
	}
	taskType = strings.TrimSpace(taskType)
	if taskType == "" {
		return ErrInvalidTask
	}
	if isNil(handler) {
		return ErrHandlerRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		return ErrRuntimeStarted
	}
	if _, found := s.handlers[taskType]; found {
		return ErrDuplicateHandler
	}
	s.handlers[taskType] = handler
	return nil
}

// MustHandle panics if registration fails.
func (s *Service) MustHandle(taskType string, handler Handler) {
	if err := s.Handle(taskType, handler); err != nil {
		panic(err)
	}
}

// Types returns a sorted snapshot of the types this service can claim.
func (s *Service) Types() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Sorted(maps.Keys(s.handlers))
}
