package memory

import (
	"container/heap"
	"context"
	"slices"
	"strings"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/internal/storeutil"
)

func matches(c storeutil.Cursor, t *scheduler.Task) bool {
	return (c.Type == "" || t.Type == c.Type) &&
		(len(c.Statuses) == 0 || slices.Contains(c.Statuses, t.Status)) &&
		(c.From.IsZero() || !t.RunAt.Before(c.From)) &&
		(c.To.IsZero() || !t.RunAt.After(c.To)) &&
		(c.ID == "" || earlier(c.At, c.ID, t.RunAt, t.ID))
}

// latestFirst is a max heap of the earliest matching records seen so far.
// Keep at most one page of pointers under the read lock, even if the store
// contains a large history of completed tasks.
type latestFirst []*scheduler.Task

func (h latestFirst) Len() int { return len(h) }
func (h latestFirst) Less(i, j int) bool {
	return earlier(h[j].RunAt, h[j].ID, h[i].RunAt, h[i].ID)
}
func (h latestFirst) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *latestFirst) Push(x any)   { *h = append(*h, x.(*scheduler.Task)) }
func (h *latestFirst) Pop() any {
	last := len(*h) - 1
	t := (*h)[last]
	*h = (*h)[:last]
	return t
}

// List returns a snapshot ordered by RunAt and ID. Only the requested
// namespace is scanned. Sorting and payload copying happen after unlock.
func (s *Store) List(ctx context.Context, space string, opts scheduler.ListOptions) (*scheduler.ListResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !storeutil.ValidName(space) {
		return nil, scheduler.ErrInvalidTask
	}
	o, err := opts.Prepare()
	if err != nil {
		return nil, err
	}
	c, err := storeutil.Position(space, o)
	if err != nil {
		return nil, err
	}
	tasks, more, err := s.matching(ctx, c, o.Limit)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(tasks, func(a, b scheduler.Task) int {
		if cmp := a.RunAt.Compare(b.RunAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ID, b.ID)
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	page := &scheduler.ListResult{Items: tasks}
	for i := range page.Items {
		page.Items[i] = tasks[i].Clone()
	}
	if more {
		last := tasks[o.Limit-1]
		c.At, c.ID = last.RunAt, last.ID
		page.NextCursor, err = c.Encode()
		if err != nil {
			return nil, err
		}
	}
	return page, nil
}

func (s *Store) matching(ctx context.Context, c storeutil.Cursor, limit int) ([]scheduler.Task, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.check(ctx); err != nil {
		return nil, false, err
	}
	ns := s.spaces[c.Namespace]
	if ns == nil {
		return nil, false, nil
	}
	h := make(latestFirst, 0, min(limit, len(ns.byKey)))
	more := false
	for _, e := range ns.byKey {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		t := &e.task
		if !matches(c, t) {
			continue
		}
		if len(h) < limit {
			heap.Push(&h, t)
			continue
		}
		more = true
		if earlier(t.RunAt, t.ID, h[0].RunAt, h[0].ID) {
			h[0] = t
			heap.Fix(&h, 0)
		}
	}
	tasks := make([]scheduler.Task, len(h))
	for i, t := range h {
		tasks[i] = *t
	}
	return tasks, more, nil
}
