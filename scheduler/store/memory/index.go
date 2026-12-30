package memory

import (
	"container/heap"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

type namespace struct {
	byKey  map[string]*entry
	byType map[string]*queue
}

// Each record occupies at most one heap. Payload, headers and backoff are
// immutable once stored, so their deep copies can be made outside the lock.
type entry struct {
	task  scheduler.Task
	owner *lease
	at    time.Time // RunAt in ready, expiration in leased
	index int
}

type queue struct {
	ready  index
	leased index
}

type index []*entry

func (h index) Len() int { return len(h) }
func (h index) Less(i, j int) bool {
	a, b := h[i], h[j]
	return earlier(a.at, a.task.ID, b.at, b.task.ID)
}
func (h index) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *index) Push(x any) {
	e := x.(*entry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *index) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	e.index = -1
	return e
}

func earlier(at time.Time, id string, other time.Time, otherID string) bool {
	if cmp := at.Compare(other); cmp != 0 {
		return cmp < 0
	}
	return id < otherID
}

func (q *queue) enqueue(e *entry) {
	e.at = e.task.RunAt
	e.owner = nil
	heap.Push(&q.ready, e)
}

// Keep expired work logically running until it is reclaimed. Moving it
// back into the RunAt index preserves ordering even across a partial batch.
func (q *queue) recoverExpired(now time.Time) {
	for len(q.leased) > 0 && !q.leased[0].at.After(now) {
		q.enqueue(heap.Pop(&q.leased).(*entry))
	}
}

// Merge the heads of the requested types. Unrelated tasks are never visited.
func nextDue(queues []*queue, now time.Time) *queue {
	var first *queue
	for _, q := range queues {
		if len(q.ready) == 0 || q.ready[0].at.After(now) {
			continue
		}
		e := q.ready[0]
		if first == nil || earlier(e.at, e.task.ID, first.ready[0].at, first.ready[0].task.ID) {
			first = q
		}
	}
	return first
}
