package redisstream

import (
	"context"
	_ "embed"
	"errors"
	"sync/atomic"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

type consumer struct {
	stream            *Stream
	cfg               messaging.ConsumerConfig
	key, group, owner string
	keys              []string // stream, delayed retries, leases, dead letters (one cluster slot)
	life              context.Context
	cancel            context.CancelFunc
	acks              ackQueue

	// Serialize receives and final cleanup, without blocking receipt settlement.
	gate         chan struct{}
	cleaned      bool
	cursor       string
	nextScan     time.Time
	nextRetry    time.Time
	directRead   bool
	privateUntil time.Time
	retried      atomic.Bool
}

func (c *consumer) LeaseDuration() time.Duration { return c.stream.opts.idle }

func (c *consumer) Receive(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
	if limit <= 0 {
		return nil, messaging.ErrInvalidReceiveLimit
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.life.Done():
		return nil, messaging.ErrConsumerClosed
	case c.gate <- struct{}{}:
	}
	defer func() { <-c.gate }()
	read, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.life, cancel)
	defer func() {
		stop()
		cancel()
	}()
	for {
		if c.life.Err() != nil {
			return nil, messaging.ErrConsumerClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := c.read(read, limit)
		if err != nil {
			c.privateUntil = time.Time{}
		}
		if c.life.Err() != nil {
			return nil, messaging.ErrConsumerClosed
		}
		// A successful read may have claimed messages concurrently with
		// cancellation. Return them to the runtime so it can drain them.
		if len(batch) > 0 {
			// Large payloads are expensive to copy through the Redis Lua
			// interpreter. Use the last batch as a hint for the next read.
			// This hint only changes where fresh entries are read.
			c.directRead = len(batch[0].Delivery.Data) >= 16<<10
			// Flush a partial Ack batch when all deliveries in this read
			// have requested Ack. Other settlements need no accounting:
			// command completion still flushes any queued work.
			if len(batch) > 1 && batch[0].Ack != nil {
				remaining := len(batch)
				for i := range batch {
					batch[i].Ack.(*receipt).remaining = &remaining
				}
			}
			return batch, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
	}
}

func (c *consumer) read(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
	noAck := c.cfg.DeliveryMode == messaging.AtMostOnce
	if !noAck && c.needsRecovery() {
		batch, err := c.recoverPending(ctx, limit)
		if err != nil || len(batch) > 0 {
			return batch, err
		}
	}
	// Clients can ignore context cancellation during socket reads. Bound the
	// wait, poll for recovery on schedule and never send BLOCK 0 (infinite).
	block := min(c.stream.opts.block, time.Second)
	if !noAck {
		block = min(block, time.Until(c.nextScan))
		// privateUntil only controls reuse on the next read. Do not turn
		// it into a periodic wakeup while an idle subscription is blocked.
		if !c.nextRetry.IsZero() {
			block = min(block, time.Until(c.nextRetry))
		}
	}
	if deadline, ok := ctx.Deadline(); ok {
		block = min(block, time.Until(deadline))
	}
	if block < time.Millisecond {
		block = -1
	}
	streams, err := c.stream.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: c.group, Consumer: c.owner, Streams: []string{c.key, ">"},
		Block: block, Count: int64(limit), NoAck: noAck,
	}).Result()
	if errors.Is(err, redis.Nil) {
		// Recheck on an idle timeout, including sub-millisecond polls.
		c.privateUntil = time.Time{}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(streams) != 1 || streams[0].Stream != c.key {
		return nil, messaging.ErrInvalidDelivery
	}
	messages := streams[0].Messages
	batch := make([]messaging.ReceivedMessage, len(messages))
	for i, m := range messages {
		batch[i], err = c.decode(m, 1)
		if err != nil {
			return nil, err
		}
	}
	return batch, nil
}

//go:embed scripts/close.lua
var closeSource string
var closeConsumer = redis.NewScript(closeSource)

func (c *consumer) Close(ctx context.Context) error {
	c.cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.gate <- struct{}{}:
	}
	defer func() { <-c.gate }()
	if c.cleaned {
		return nil
	}
	if err := closeConsumer.Run(ctx, c.stream.client, c.keys[:3], c.group, c.owner).Err(); err != nil {
		return err
	}
	c.cleaned = true
	return nil
}
