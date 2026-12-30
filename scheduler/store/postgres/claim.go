package postgres

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// Leave a positive lease even when the requested duration is below the
// database clock resolution. Avoid overflowing the maximum Go duration.
func micros(d time.Duration) int64 { return (d - 1).Microseconds() + 1 }

// ClaimDue locks only eligible records, skipping rows owned by another
// transaction. No locks or connections are held while the handler runs.
func (s *Store) ClaimDue(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if !textOK(r.Namespace) || !textOK(r.WorkerID) {
		return nil, scheduler.ErrInvalidClaim
	}
	if len(r.Types) == 0 {
		return nil, nil
	}
	for _, typ := range r.Types {
		if !textOK(typ) {
			return nil, scheduler.ErrInvalidClaim
		}
	}
	args := params{r.Namespace, r.WorkerID, micros(r.LeaseDuration), r.Limit}
	query := `WITH due AS (
		SELECT id FROM wego_scheduler_tasks
		WHERE namespace=$1 AND task_type IN ` + in(&args, r.Types) + `
		  AND ((status='pending' AND run_at <= statement_timestamp())
		    OR (status='running' AND lease_until <= statement_timestamp()))
		ORDER BY run_at,id LIMIT $4 FOR UPDATE SKIP LOCKED
	), claimed AS (
		UPDATE wego_scheduler_tasks AS t
		SET status='running', attempt=t.attempt+1, worker_id=$2,
		    lease_token=gen_random_uuid()::text,
		    lease_until=clock_timestamp()+$3::bigint * interval '1 microsecond',
		    updated_at=clock_timestamp()
		FROM due WHERE t.id=due.id
		RETURNING t.*
	)
	SELECT ` + columns + `, lease_token FROM claimed ORDER BY run_at,id`

	// Roll back the whole batch if scanning fails. Only hand out handles
	// after a successful commit.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, txError(ctx, err)
	}
	defer rows.Close()
	var claims []scheduler.Claim
	for rows.Next() {
		var token string
		t, err := scanTask(rows, &token)
		if err != nil {
			return nil, err
		}
		l := &lease{db: s.db, ns: t.Namespace, id: t.ID, token: token}
		claims = append(claims, scheduler.Claim{Task: *t, Lease: l})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, txError(ctx, err)
	}
	return claims, nil
}
