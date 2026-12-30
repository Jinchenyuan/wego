package redisstream

import (
	"context"
	_ "embed"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

//go:embed scripts/recover.lua
var recoverySource string
var recoverEntries = redis.NewScript(recoverySource)

func (c *consumer) recoverPending(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
	cursor := ""
	if !time.Now().Before(c.nextScan) {
		cursor = c.cursor
	}
	// Limit Lua work and stack use even for very large Receive limits.
	rows, err := recoverEntries.Run(ctx, c.stream.client, c.keys[:3], c.group, c.owner,
		min(limit, 128), c.stream.opts.idle.Milliseconds(), cursor, c.directRead).Slice()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, messaging.ErrInvalidDelivery
	}
	next, ok := rows[0].(string)
	wait, valid := rows[1].(int64)
	if !ok || !valid {
		return nil, messaging.ErrInvalidDelivery
	}
	c.nextRetry = time.Time{}
	if wait >= 0 {
		// Redis decides eligibility. This is only a hint for the next read.
		c.nextRetry = time.Now().Add(time.Duration(min(wait, 1000)) * time.Millisecond)
	}
	if next != "" {
		c.cursor = next
		if next == "0-0" {
			c.nextScan = time.Now().Add(c.stream.opts.interval)
		}
	}
	batch := make([]messaging.ReceivedMessage, 0, len(rows)-2)
	for _, row := range rows[2:] {
		fields, ok := row.([]any)
		if !ok || (len(fields) != 3 && len(fields) != 8) {
			return nil, messaging.ErrInvalidDelivery
		}
		id, okID := fields[0].(string)
		attempt, okAttempt := fields[1].(int64)
		if !okID || !okAttempt {
			return nil, messaging.ErrInvalidDelivery
		}
		if len(fields) == 8 {
			msg, err := c.received(decodeFields(id, c.cfg, int(attempt), fields[2:]))
			if err != nil {
				return nil, err
			}
			batch = append(batch, msg)
			continue
		}
		kvs, okFields := fields[2].([]any)
		if !okFields || len(kvs)%2 != 0 {
			return nil, messaging.ErrInvalidDelivery
		}
		m := redis.XMessage{ID: id, Values: make(map[string]any, len(kvs)/2)}
		for i := 0; i < len(kvs); i += 2 {
			key, ok := kvs[i].(string)
			if !ok {
				return nil, messaging.ErrInvalidDelivery
			}
			m.Values[key] = kvs[i+1]
		}
		msg, err := c.decode(m, int(attempt))
		if err != nil {
			return nil, err
		}
		batch = append(batch, msg)
	}
	return batch, nil
}
