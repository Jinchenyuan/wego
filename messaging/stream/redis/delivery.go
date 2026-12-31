package redisstream

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

func (c *consumer) decode(m redis.XMessage, attempt int) (messaging.ReceivedMessage, error) {
	return c.received(decodeDelivery(m, c.cfg, attempt))
}

func (c *consumer) received(d messaging.Delivery, err error) (messaging.ReceivedMessage, error) {
	if err != nil {
		return messaging.ReceivedMessage{}, err
	}
	msg := messaging.ReceivedMessage{Delivery: d}
	if c.cfg.DeliveryMode == messaging.AtLeastOnce {
		msg.Ack = &receipt{c: c, id: d.EntryID, attempt: d.Attempt}
	}
	return msg, nil
}

func decodeDelivery(m redis.XMessage, cfg messaging.ConsumerConfig, attempt int) (messaging.Delivery, error) {
	v := m.Values
	return decodeFields(m.ID, cfg, attempt, []any{v["id"], v["key"], v["type"], v["data"], v["headers"], v["published"]})
}

func decodeFields(entry string, cfg messaging.ConsumerConfig, attempt int, values []any) (messaging.Delivery, error) {
	id, okID := values[0].(string)
	key, okKey := values[1].(string)
	typ, okType := values[2].(string)
	data, okData := values[3].(string)
	headers, okHeaders := values[4].(string)
	published, _ := values[5].(string)
	ns, err := strconv.ParseInt(published, 10, 64)
	if err != nil || !okID || !okKey || !okType || !okData || !okHeaders {
		return messaging.Delivery{}, fmt.Errorf("%w: malformed fields in Redis entry %s", messaging.ErrInvalidDelivery, entry)
	}
	d := messaging.Delivery{
		Message: messaging.Message{MessageID: id, Key: key, Type: typ, Data: []byte(data)},
		EntryID: entry, Topic: cfg.Topic, Group: cfg.Group, Consumer: cfg.Consumer,
		Attempt: attempt, PublishedAt: time.Unix(0, ns).UTC(),
	}
	switch headers {
	case "null":
	case "{}":
		d.Headers = make(map[string]string)
	default:
		if json.Unmarshal([]byte(headers), &d.Headers) != nil {
			return messaging.Delivery{}, fmt.Errorf("%w: invalid message in Redis entry %s", messaging.ErrInvalidDelivery, entry)
		}
	}
	if d.Validate() != nil {
		return messaging.Delivery{}, fmt.Errorf("%w: invalid message in Redis entry %s", messaging.ErrInvalidDelivery, entry)
	}
	return d, nil
}

//go:embed scripts/settle.lua
var settleSource string
var settleEntry = redis.NewScript(settleSource)

type receipt struct {
	c         *consumer
	id        string
	attempt   int
	mu        sync.Mutex
	done      bool
	remaining *int // shared by one read, protected by c.acks.mu
}

func (r *receipt) Ack(ctx context.Context) error {
	return r.transition(ctx, "ack", 0, "")
}

func (r *receipt) Retry(ctx context.Context, delay time.Duration) error {
	if delay < 0 {
		return messaging.ErrInvalidRetryPolicy
	}
	return r.transition(ctx, "retry", delay, "")
}

func (r *receipt) DeadLetter(ctx context.Context, reason string) error {
	return r.transition(ctx, "dead_letter", 0, reason)
}

func (r *receipt) Extend(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return fmt.Errorf("%w: lease duration must be positive", messaging.ErrInvalidOption)
	}
	return r.transition(ctx, "extend", duration, "")
}

func (r *receipt) transition(ctx context.Context, op string, duration time.Duration, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return messaging.ErrAlreadySettled
	}
	c := r.c
	if c.life.Err() != nil {
		return messaging.ErrStaleDelivery
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if op == "ack" {
		err = c.ack(ctx, r)
	} else {
		err = r.apply(ctx, op, duration, reason)
	}
	if err == nil && op != "extend" {
		r.done = true
	}
	return err
}

func (r *receipt) apply(ctx context.Context, op string, duration time.Duration, reason string) error {
	c := r.c
	ms := duration.Milliseconds()
	if duration%time.Millisecond != 0 {
		ms++
	}
	ok, err := settleEntry.Run(ctx, c.stream.client, c.keys, c.group, c.owner, r.id, r.attempt,
		op, ms, reason, c.cfg.Consumer, c.cfg.Topic, c.cfg.Group).Int()
	if op == "retry" && c.cfg.Group == "" {
		// A lost reply can also mean Redis has already parked the entry.
		c.retried.Store(true)
	}
	if err != nil {
		return err
	}
	if ok != 1 {
		return messaging.ErrStaleDelivery
	}
	return nil
}
