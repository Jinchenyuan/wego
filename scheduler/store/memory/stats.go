package memory

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/internal/storeutil"
)

// StoreStats visits the namespace's active heaps, excluding terminal history.
func (s *Store) StoreStats(ctx context.Context, namespace string) (scheduler.StoreStats, error) {
	var stats scheduler.StoreStats
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.check(ctx); err != nil {
		return stats, err
	}
	if !storeutil.ValidName(namespace) {
		return stats, scheduler.ErrInvalidTask
	}
	ns := s.spaces[namespace]
	if ns == nil {
		return stats, nil
	}
	now := time.Now()
	for _, q := range ns.byType {
		for _, e := range q.ready {
			if err := ctx.Err(); err != nil {
				return scheduler.StoreStats{}, err
			}
			// A partial claim can leave expired running work on the ready heap.
			if e.task.Status == scheduler.StatusRunning {
				stats.Running++
				stats.Expired++
				continue
			}
			stats.Pending++
			if e.at.After(now) {
				stats.Scheduled++
			} else {
				stats.Due++
				stats.OldestDueDelay = max(stats.OldestDueDelay, now.Sub(e.at))
			}
		}
		stats.Running += int64(len(q.leased))
		for _, e := range q.leased {
			if err := ctx.Err(); err != nil {
				return scheduler.StoreStats{}, err
			}
			if !e.at.After(now) {
				stats.Expired++
			}
		}
	}
	return stats, nil
}
