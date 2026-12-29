package redisstream

import (
	"context"
	_ "embed"
	"errors"
	"time"

	ps "github.com/Jinchenyuan/wego/pubsub"
	"github.com/redis/go-redis/v9"
)

type consumer struct {
	stream            *Stream
	cfg               ps.ConsumerConfig
	key, group, owner string
	keys              []string // stream, delayed retries, leases, dead letters (one cluster slot)
	life              context.Context
	cancel            context.CancelFunc

	// Serialize receives and final cleanup, without blocking receipt settlement.
	gate       chan struct{}
	cleaned    bool
	cursor     string
	nextScan   time.Time
	nextRetry  time.Time
	directRead bool
}

func (c *consumer) LeaseDuration() time.Duration { return c.stream.opts.idle }

func (c *consumer) Receive(ctx context.Context, limit int) ([]ps.ReceivedMessage, error) {
	if limit <= 0 {
		return nil, ps.ErrInvalidReceiveLimit
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.life.Done():
		return nil, ps.ErrConsumerClosed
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
			return nil, ps.ErrConsumerClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := c.read(read, limit)
		if c.life.Err() != nil {
			return nil, ps.ErrConsumerClosed
		}
		// A successful read may have claimed messages concurrently with
		// cancellation. Return them to the runtime so it can drain them.
		if len(batch) > 0 {
			// Large payloads are expensive to copy through the Redis Lua
			// interpreter. Use the last batch as a hint for the next read.
			// This only changes where fresh entries are read, never priority.
			c.directRead = len(batch[0].Delivery.Data) >= 16<<10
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

func (c *consumer) read(ctx context.Context, limit int) ([]ps.ReceivedMessage, error) {
	noAck := c.cfg.DeliveryMode == ps.AtMostOnce
	if !noAck {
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
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(streams) != 1 || streams[0].Stream != c.key {
		return nil, ps.ErrInvalidDelivery
	}
	messages := streams[0].Messages
	batch := make([]ps.ReceivedMessage, len(messages))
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
