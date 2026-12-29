package redisstream

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	ps "github.com/Jinchenyuan/wego/pubsub"
	"github.com/redis/go-redis/v9"
)

func (c *consumer) decode(m redis.XMessage, attempt int) (ps.ReceivedMessage, error) {
	return c.received(decodeDelivery(m, c.cfg, attempt))
}

func (c *consumer) received(d ps.Delivery, err error) (ps.ReceivedMessage, error) {
	if err != nil {
		return ps.ReceivedMessage{}, err
	}
	msg := ps.ReceivedMessage{Delivery: d}
	if c.cfg.DeliveryMode == ps.AtLeastOnce {
		msg.Ack = &receipt{c: c, id: d.EntryID, attempt: d.Attempt}
	}
	return msg, nil
}

func decodeDelivery(m redis.XMessage, cfg ps.ConsumerConfig, attempt int) (ps.Delivery, error) {
	v := m.Values
	return decodeFields(m.ID, cfg, attempt, []any{v["id"], v["key"], v["type"], v["data"], v["headers"], v["published"]})
}

func decodeFields(entry string, cfg ps.ConsumerConfig, attempt int, values []any) (ps.Delivery, error) {
	id, okID := values[0].(string)
	key, okKey := values[1].(string)
	typ, okType := values[2].(string)
	data, okData := values[3].(string)
	headers, okHeaders := values[4].(string)
	published, _ := values[5].(string)
	ns, err := strconv.ParseInt(published, 10, 64)
	if err != nil || !okID || !okKey || !okType || !okData || !okHeaders {
		return ps.Delivery{}, fmt.Errorf("%w: malformed fields in Redis entry %s", ps.ErrInvalidDelivery, entry)
	}
	d := ps.Delivery{
		Message: ps.Message{MessageID: id, Key: key, Type: typ, Data: []byte(data)},
		EntryID: entry, Topic: cfg.Topic, Group: cfg.Group, Consumer: cfg.Consumer,
		Attempt: attempt, PublishedAt: time.Unix(0, ns).UTC(),
	}
	if (headers != "null" && json.Unmarshal([]byte(headers), &d.Headers) != nil) || d.Validate() != nil {
		return ps.Delivery{}, fmt.Errorf("%w: invalid message in Redis entry %s", ps.ErrInvalidDelivery, entry)
	}
	return d, nil
}

//go:embed scripts/settle.lua
var settleSource string
var settleEntry = redis.NewScript(settleSource)

type receipt struct {
	c       *consumer
	id      string
	attempt int
	mu      sync.Mutex
	done    bool
}

func (r *receipt) Ack(ctx context.Context) error {
	return r.transition(ctx, "ack", 0, "")
}

func (r *receipt) Retry(ctx context.Context, delay time.Duration) error {
	if delay < 0 {
		return ps.ErrInvalidRetryPolicy
	}
	return r.transition(ctx, "retry", delay, "")
}

func (r *receipt) DeadLetter(ctx context.Context, reason string) error {
	return r.transition(ctx, "dead_letter", 0, reason)
}

func (r *receipt) Extend(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return fmt.Errorf("%w: lease duration must be positive", ps.ErrInvalidOption)
	}
	return r.transition(ctx, "extend", duration, "")
}

func (r *receipt) transition(ctx context.Context, op string, duration time.Duration, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return ps.ErrAlreadySettled
	}
	c := r.c
	if c.life.Err() != nil {
		return ps.ErrStaleDelivery
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ms := duration.Milliseconds()
	if duration%time.Millisecond != 0 {
		ms++
	}
	ok, err := settleEntry.Run(ctx, c.stream.client, c.keys, c.group, c.owner, r.id, r.attempt,
		op, ms, reason, c.cfg.Consumer, c.cfg.Topic, c.cfg.Group).Int()
	if err != nil {
		return err
	}
	if ok != 1 {
		return ps.ErrStaleDelivery
	}
	r.done = op != "extend"
	return nil
}
