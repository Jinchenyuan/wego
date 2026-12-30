package postgres

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// StoreStats counts active rows using the same statement clock for all
// predicates. It neither claims work nor changes expired leases.
func (s *Store) StoreStats(ctx context.Context, namespace string) (scheduler.StoreStats, error) {
	var stats scheduler.StoreStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if !nameOK(namespace) {
		return stats, scheduler.ErrInvalidTask
	}
	var now, oldest time.Time
	err := s.db.QueryRowContext(ctx, `SELECT
		count(*) FILTER (WHERE status='pending'),
		count(*) FILTER (WHERE status='pending' AND run_at<=statement_timestamp()),
		count(*) FILTER (WHERE status='running'),
		count(*) FILTER (WHERE status='running' AND lease_until<=statement_timestamp()),
		statement_timestamp(),
		coalesce(min(run_at) FILTER (WHERE status='pending' AND run_at<=statement_timestamp()), statement_timestamp())
		FROM wego_scheduler_tasks WHERE namespace=$1 AND status IN ('pending','running')`, namespace).
		Scan(&stats.Pending, &stats.Due, &stats.Running, &stats.Expired, &now, &oldest)
	if err != nil {
		return scheduler.StoreStats{}, err
	}
	stats.Scheduled = stats.Pending - stats.Due
	stats.OldestDueDelay = now.Sub(oldest)
	return stats, nil
}
