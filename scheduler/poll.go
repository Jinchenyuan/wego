package scheduler

import (
	"errors"
	"sync"
	"time"
)

type assignment struct {
	claim     Claim
	requested time.Time
}

func (r *execution) run() {
	n := r.service.opts.concurrency
	jobs := make(chan assignment)
	// Each worker can return one slot after the poller has exited.
	finished := make(chan struct{}, n)
	var workers sync.WaitGroup
	for range n {
		workers.Go(func() {
			for job := range jobs {
				r.process(job)
				finished <- struct{}{}
			}
		})
	}
	r.poll(jobs, finished)
	close(jobs)
	workers.Wait()
	r.finish()
}

// Only the poller updates free. A slot stays reserved through settlement.
// Even a batch returned concurrently with Stop goes to workers, which
// release claims that have not started yet.
func (r *execution) poll(jobs chan<- assignment, finished <-chan struct{}) {
	s := r.service
	o := &s.opts
	req := ClaimRequest{Namespace: o.namespace, Types: s.Types(), WorkerID: o.workerID, LeaseDuration: o.leaseDuration}
	free, failures := o.concurrency, 0
	for r.reads.Err() == nil {
		if free == 0 {
			select {
			case <-r.reads.Done():
				return
			case <-finished:
				free++
			}
		}
		for len(finished) > 0 {
			<-finished
			free++
		}
		if r.reads.Err() != nil {
			return
		}
		req.Limit = free
		requested := time.Now()
		batch, err := o.store.ClaimDue(r.reads, req)
		if len(batch) > free || (len(batch) > 0 && err != nil) || !s.validClaims(batch) {
			err = errors.Join(ErrInvalidStoreResult, err)
			if o.observer != nil {
				o.emit(Event{Kind: EventClaim, Err: err, Duration: time.Since(requested)})
			}
			r.fail(r.failure("claim", nil, err))
			return
		}
		if o.observer != nil {
			o.emit(Event{Kind: EventClaim, Count: len(batch), Err: err, Duration: time.Since(requested)})
		}
		if err != nil {
			if r.reads.Err() != nil && errors.Is(err, r.reads.Err()) {
				return
			}
			e := r.failure("claim", nil, err)
			if failures >= 3 || errors.Is(err, ErrStoreClosed) || errors.Is(err, ErrInvalidClaim) || errors.Is(err, ErrInvalidStoreResult) {
				r.fail(e)
				return
			}
			r.report(e)
			select {
			case <-r.reads.Done():
				return
			case <-time.After(100 * time.Millisecond << failures):
			}
			failures++
			continue
		}
		failures = 0
		if len(batch) == 0 {
			select {
			case <-r.reads.Done():
				return
			case <-r.wakeup:
			case <-finished:
				free++
			case <-time.After(o.pollInterval):
			}
			continue
		}
		free -= len(batch)
		for _, c := range batch {
			jobs <- assignment{claim: c, requested: requested}
		}
	}
}

// Validate the entire batch before dispatching any handler. Registration
// stays frozen throughout execution, so the map is safe to read directly.
func (s *Service) validClaims(batch []Claim) bool {
	var seen map[string]bool
	if len(batch) > 1 {
		seen = make(map[string]bool, len(batch))
	}
	for i := range batch {
		t := &batch[i].Task
		if !s.validResult(t) || t.Status != StatusRunning || s.handlers[t.Type] == nil ||
			t.FailureCount < 0 || t.Attempt <= t.FailureCount || t.Retry.Validate() != nil || isNil(batch[i].Lease) {
			return false
		}
		if seen != nil {
			if seen[t.ID] {
				return false
			}
			seen[t.ID] = true
		}
	}
	return true
}
