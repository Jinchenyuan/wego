package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/internal/storeutil"
)

// Only placeholder numbers are interpolated. Values go through database/sql.
type params []any

func (p *params) add(v any) string {
	*p = append(*p, v)
	return fmt.Sprintf("$%d", len(*p))
}

func in[T ~string](args *params, values []T) string {
	names := make([]string, len(values))
	for i, v := range values {
		names[i] = args.add(string(v))
	}
	return "(" + strings.Join(names, ",") + ")"
}

// List pages in ascending (run_at, id) order with all filters applied in SQL.
func (s *Store) List(ctx context.Context, ns string, opts scheduler.ListOptions) (*scheduler.ListResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !nameOK(ns) {
		return nil, scheduler.ErrInvalidTask
	}
	o, err := opts.Prepare()
	if err != nil {
		return nil, err
	}
	c, err := storeutil.Position(ns, o)
	if err != nil || !textOK(c.Type) || !textOK(c.ID) {
		return nil, scheduler.ErrInvalidList
	}
	q := `SELECT ` + columns + ` FROM wego_scheduler_tasks WHERE namespace=$1`
	args := params{ns}
	if c.Type != "" {
		q += " AND task_type=" + args.add(c.Type)
	}
	if len(c.Statuses) > 0 {
		q += " AND status IN " + in(&args, c.Statuses)
	}
	if !c.From.IsZero() {
		q += " AND run_at>=" + args.add(instant(c.From))
	}
	if !c.To.IsZero() {
		q += " AND run_at<=" + args.add(instant(c.To))
	}
	if c.ID != "" {
		q += " AND (run_at,id)>(" + args.add(c.At) + "," + args.add(c.ID) + ")"
	}
	q += " ORDER BY run_at,id LIMIT " + args.add(o.Limit+1)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := &scheduler.ListResult{}
	for rows.Next() {
		if len(page.Items) == o.Limit {
			last := page.Items[o.Limit-1]
			c.At, c.ID = last.RunAt, last.ID
			page.NextCursor, err = c.Encode()
			if err != nil {
				return nil, err
			}
			continue
		}
		item, err := scanTask(rows, nil)
		if err != nil {
			return nil, err
		}
		page.Items = append(page.Items, *item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page, nil
}
