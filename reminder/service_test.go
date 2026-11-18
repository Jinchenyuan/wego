package reminder

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/logger"
)

func TestRetryDelayFallsBackToLastBucket(t *testing.T) {
	svc := &Service{
		opts: options{
			retryDelays: []time.Duration{time.Second, 2 * time.Second, 3 * time.Second},
		},
	}

	if got := svc.retryDelay(1); got != time.Second {
		t.Fatalf("expected first retry delay, got %s", got)
	}

	if got := svc.retryDelay(5); got != 3*time.Second {
		t.Fatalf("expected last retry delay bucket, got %s", got)
	}
}

func TestDefaultOptions(t *testing.T) {
	opts := defaultOptions()

	if opts.name != "reminder" {
		t.Fatalf("expected default name reminder, got %q", opts.name)
	}
	if opts.pollInterval <= 0 {
		t.Fatalf("expected positive poll interval, got %s", opts.pollInterval)
	}
	if opts.batchSize <= 0 {
		t.Fatalf("expected positive batch size, got %d", opts.batchSize)
	}
	if opts.processingTTL <= 0 {
		t.Fatalf("expected positive processing ttl, got %s", opts.processingTTL)
	}
}

func TestWithProcessingTTL(t *testing.T) {
	opts := defaultOptions()
	WithProcessingTTL(15 * time.Second)(&opts)

	if opts.processingTTL != 15*time.Second {
		t.Fatalf("expected processing ttl to be updated, got %s", opts.processingTTL)
	}
}

func TestDispatchBatchHonorsConcurrencyLimit(t *testing.T) {
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	serviceLogger := logger.NewLogger("reminder-dispatch-test")
	serviceLogger.SetLevel(logger.Error)
	serviceLogger.SetOutput(io.Discard)

	service := NewService(nil, NotifierFunc(func(context.Context, *Reminder) error {
		current := active.Add(1)
		for previous := maxActive.Load(); current > previous && !maxActive.CompareAndSwap(previous, current); previous = maxActive.Load() {
		}
		started <- struct{}{}
		<-release
		active.Add(-1)
		return errors.New("expected notifier failure")
	}), WithDispatchConcurrency(2), WithLogger(serviceLogger))

	items := []*Reminder{{Key: "one", MaxRetry: 1}, {Key: "two", MaxRetry: 1}, {Key: "three", MaxRetry: 1}}
	done := make(chan error, 1)
	go func() { done <- service.dispatchBatch(context.Background(), items) }()

	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("batch did not start two notifier calls concurrently")
		}
	}
	select {
	case <-started:
		close(release)
		t.Fatal("batch exceeded configured concurrency")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("expected dispatch errors from the test notifier")
	}
	if got := maxActive.Load(); got != 2 {
		t.Fatalf("maximum active notifier calls = %d, want 2", got)
	}
}
