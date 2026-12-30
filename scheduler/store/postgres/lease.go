package postgres

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// The mutex distinguishes concurrent calls on one settled handle from a
// different owner. The database token is the authority across processes.
type lease struct {
	db            *sql.DB
	ns, id, token string
	mu            sync.Mutex
	settled       bool
}

// Take the row lock before sampling wall time. A statement that blocks on
// another transaction cannot use its earlier start time to revive a lease.
const lockOwner = `WITH locked AS MATERIALIZED (
	SELECT id,lease_until FROM wego_scheduler_tasks
	WHERE namespace=$1 AND id=$2 AND lease_token=$3 AND status='running'
	FOR UPDATE
), owner AS MATERIALIZED (
	SELECT id,lease_until,clock_timestamp() AS ts FROM locked
)
UPDATE wego_scheduler_tasks AS t SET updated_at=owner.ts, `

const checkExpiry = ` FROM owner WHERE t.id=owner.id AND owner.lease_until>owner.ts`
const clearLease = `worker_id=NULL, lease_token=NULL, lease_until=NULL, `

func (l *lease) update(ctx context.Context, terminal bool, change string, extra ...any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.settled {
		return scheduler.ErrAlreadySettled
	}
	if terminal {
		change = clearLease + change
	}
	args := append([]any{l.ns, l.id, l.token}, extra...)
	result, err := l.db.ExecContext(ctx, lockOwner+change+checkExpiry, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return scheduler.ErrLeaseLost
	}
	l.settled = terminal
	return nil
}

func (l *lease) Extend(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return scheduler.ErrInvalidLease
	}
	return l.update(ctx, false, `lease_until=greatest(owner.lease_until, owner.ts+$4::bigint * interval '1 microsecond')`, micros(d))
}

func (l *lease) Complete(ctx context.Context) error {
	return l.update(ctx, true, `status='succeeded', completed_at=owner.ts, last_error=''`)
}

// Arbitrary handler errors can include bytes PostgreSQL text cannot store.
// Keep the failure record and replace unrepresentable characters.
func reasonText(reason string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(reason, "�"), "\x00", "�")
}

func (l *lease) Retry(ctx context.Context, at time.Time, reason string) error {
	if at.IsZero() {
		return scheduler.ErrInvalidTask
	}
	return l.update(ctx, true, `status='pending', failure_count=failure_count+1, run_at=$4, last_error=$5`, instant(at), reasonText(reason))
}

func (l *lease) Fail(ctx context.Context, reason string) error {
	return l.update(ctx, true, `status='failed', failure_count=failure_count+1, completed_at=owner.ts, last_error=$4`, reasonText(reason))
}

func (l *lease) Release(ctx context.Context) error {
	return l.update(ctx, true, `status='pending', attempt=attempt-1`)
}
