package schedulerbench

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/postgres"
	"github.com/uptrace/bun/driver/pgdriver"
)

// Capture the actual claim statement and bind arguments on a single
// connection. This keeps EXPLAIN in sync with the production adapter.
type captureConnector struct {
	driver.Connector
	query string
	args  []any
}

type captureConn struct {
	driver.Conn
	capture *captureConnector
}

func (c *captureConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return captureConn{conn, c}, nil
}

func (c captureConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.capture.query = q
	c.capture.args = nil
	for _, a := range args {
		c.capture.args = append(c.capture.args, a.Value)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func TestClaimPlan(t *testing.T) {
	if os.Getenv("WEGO_SCHEDULER_RUN") != "profile" {
		t.Skip("run.sh profile")
	}
	b := open(t, "Postgres")
	ctx := t.Context()
	connector := &captureConnector{Connector: pgdriver.NewConnector(pgdriver.WithDSN(os.Getenv("WEGO_POSTGRES_TEST_DSN")), pgdriver.WithConnParams(map[string]any{"search_path": b.schema}))}
	db := sql.OpenDB(connector)
	defer db.Close()
	s, err := postgres.New(db)
	check(t, err)
	_, err = s.ClaimDue(ctx, scheduler.ClaimRequest{Namespace: namespace, WorkerID: "profile", Types: []string{"job"}, Limit: 16, LeaseDuration: time.Minute})
	check(t, err)
	_, err = b.db.ExecContext(ctx, `INSERT INTO wego_scheduler_tasks
 (id,namespace,task_key,task_type,payload,headers,run_at,retry_policy,status,completed_at)
 SELECT i::text,'orders',i::text,'job',repeat('x',256)::bytea,'{}',statement_timestamp(),
 '{"MaxAttempts":1,"Backoff":null}',CASE WHEN i<=9900 THEN 'succeeded' ELSE 'pending' END,
 CASE WHEN i<=9900 THEN statement_timestamp() END FROM generate_series(1,10000) i`)
	check(t, err)
	_, err = b.db.ExecContext(ctx, "ANALYZE wego_scheduler_tasks")
	check(t, err)
	tx, err := b.db.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+connector.query, connector.args...)
	check(t, err)
	defer rows.Close()
	for rows.Next() {
		var line string
		check(t, rows.Scan(&line))
		t.Log(line)
	}
	check(t, rows.Err())
}
