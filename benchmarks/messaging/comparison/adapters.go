package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	wegoredis "github.com/Jinchenyuan/wego/messaging/stream/redis"
	wmredis "github.com/ThreeDotsLabs/watermill-redisstream/pkg/redisstream"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/pubsub/gochannel"
	"github.com/redis/go-redis/v9"
)

var rejected = errors.New("first attempt rejected")
var groups = []string{"first", "second"}

const topic = "orders"
const block = 20 * time.Millisecond

func (r *run) wego(remote bool) {
	var stream messaging.Stream
	if remote {
		s, err := wegoredis.New(r.client, wegoredis.WithPrefix(r.key), wegoredis.WithBlock(block))
		check(err)
		stream = s
		r.key += ":{b3JkZXJz}:stream"
	} else {
		s, err := memory.New(memory.WithCapacity(capacity))
		check(err)
		stream = s
		r.add(func() error { return s.Close(context.Background()) })
	}
	record := func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
		if r.Scenario == "headers" {
			require(info.Headers["trace"] == info.MessageID, "missing publish header")
			info.Headers["trace"] = "consume"
		}
		t := time.Now()
		return ctx, func(result messaging.Result) {
			end := time.Now()
			check(result.SettlementErr)
			if result.Settlement == "retry" {
				require(info.Attempt == 1 && r.Scenario == "retry" && errors.Is(result.HandlerErr, rejected), "unexpected retry")
				return
			}
			check(result.Err)
			require(result.Settlement == "ack" && info.Attempt == r.attempts(), "incorrect settlement")
			g := 0
			if info.Group == groups[1] {
				g = 1
			}
			r.finish(event{number(info.MessageID), g, t, end})
		}, nil
	}
	services := 1
	if r.Scenario == "compete" {
		services = 2
	}
	for member := range services {
		opts := []messaging.Option{messaging.WithStream(stream), messaging.WithConsumeMiddleware(record),
			messaging.WithErrorHandler(func(e messaging.RuntimeError) {
				if e.Operation != "handle" || !errors.Is(e, rejected) {
					panic(e)
				}
			})}
		if r.Scenario == "headers" {
			opts = append(opts, messaging.WithPublishMiddleware(func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
				info.Headers["trace"] = info.MessageID
				return ctx, nil, nil
			}))
		}
		svc, err := messaging.New(opts...)
		check(err)
		for g := range r.groups() {
			group := groups[g]
			if r.Scenario == "private" {
				group = ""
			}
			svc.MustSubscribe(messaging.Subscription{Topic: topic, Group: group, Concurrency: r.Workers / services,
				Retry: messaging.RetryPolicy{MaxDeliver: r.attempts()},
				Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
					if r.Scenario == "headers" {
						require(d.Headers["trace"] == d.MessageID && d.Headers["source"] == "caller", "handler header mismatch")
					}
					if !r.handle(number(d.MessageID), g, member, d.Data) {
						return rejected
					}
					return nil
				})})
		}
		if r.groups() > 0 {
			check(svc.Start(r.ctx))
			r.add(func() error { return svc.Stop(context.Background()) })
		}
		if member == 0 {
			var headers map[string]string
			if r.Scenario == "headers" {
				headers = map[string]string{"source": "caller"}
			}
			r.publish = func(id string, data []byte) error {
				_, err := svc.Publish(r.ctx, topic, messaging.Message{MessageID: id, Data: data, Headers: headers})
				return err
			}
		}
	}
	// verifyStream checks the physical Redis group, including private groups.
	if r.Scenario == "private" {
		return
	}
	r.checkGroup = func() {
		for g := range r.groups() {
			status, err := stream.(messaging.StatsProvider).GroupStats(r.ctx, topic, groups[g])
			check(err)
			require(status.Lag == 0 && status.Pending == 0 && status.Delayed == 0 && status.DeadLetters == 0, "Wego backlog")
		}
	}
}

// Watermill's subscriber serializes processMessage per subscription.
// Ack closes a channel consumed before XAck. Each subscription has its own
// wrapper, while all readers and writers borrow the same connection pool.
type ackClient struct {
	redis.UniversalClient
	r       *run
	pending event
}

func (c *ackClient) Close() error { return nil }
func (c *ackClient) XAck(ctx context.Context, key, group string, ids ...string) *redis.IntCmd {
	cmd := c.UniversalClient.XAck(ctx, key, group, ids...)
	end := time.Now()
	check(cmd.Err())
	e := c.pending
	require(e.id > 0 && key == c.r.key && group == groups[e.group] && len(ids) == 1 && cmd.Val() == 1, "unmatched XACK")
	c.pending = event{}
	e.end = end
	c.r.finish(e)
	return cmd
}
func (r *run) watermill(remote bool) {
	var publisher message.Publisher
	var ch *gochannel.GoChannel
	name := topic
	if remote {
		name = r.key
		p, err := wmredis.NewPublisher(wmredis.PublisherConfig{Client: &ackClient{UniversalClient: r.client, r: r}}, nil)
		check(err)
		publisher = p
	} else {
		ch = gochannel.NewGoChannel(gochannel.Config{OutputChannelBuffer: capacity}, nil)
		publisher = ch
	}
	r.add(publisher.Close)
	r.publish = func(id string, data []byte) error { return publisher.Publish(name, message.NewMessage(id, data)) }
	for g := range r.groups() {
		var shared <-chan *message.Message
		if !remote {
			msgs, err := ch.Subscribe(r.ctx, name)
			check(err)
			shared = msgs
		}
		for w := range r.Workers {
			inbox := shared
			var client *ackClient
			if remote {
				client = &ackClient{UniversalClient: r.client, r: r}
				sub, err := wmredis.NewSubscriber(wmredis.SubscriberConfig{Client: client, Consumer: "c" + strconv.Itoa(w),
					ConsumerGroup: groups[g], BlockTime: block, DisableIndefiniteInitialBlock: true, OldestId: "0",
					ClaimInterval: 5 * time.Second, MaxIdleTime: time.Minute, NackResendSleep: wmredis.NoSleep,
					ShouldStopOnReadErrors: func(err error) bool {
						if r.ctx.Err() == nil {
							panic(err)
						}
						return true
					}}, nil)
				check(err)
				inbox, err = sub.Subscribe(r.ctx, name)
				check(err)
				r.add(sub.Close)
			}
			r.worker(func() {
				for m := range inbox {
					start := time.Now()
					id := number(m.UUID)
					if !r.handle(id, g, w%2, m.Payload) {
						require(m.Nack(), "Nack rejected")
						continue
					}
					e := event{id: id, group: g, start: start}
					if client != nil {
						client.pending = e
					}
					require(m.Ack(), "Ack rejected")
					if client == nil {
						e.end = time.Now()
						r.finish(e)
					}
				}
			})
		}
	}
}

type packet struct {
	id   string
	data []byte
}

func (r *run) channel() {
	queues := make([]chan packet, r.groups())
	for g := range queues {
		q := make(chan packet, capacity)
		queues[g] = q
		r.add(func() error { close(q); return nil })
		for range r.Workers {
			r.worker(func() {
				for p := range q {
					start := time.Now()
					id := number(p.id)
					require(r.handle(id, g, 0, p.data), "no native retry")
					r.finish(event{id, g, start, time.Now()})
				}
			})
		}
	}
	r.publish = func(id string, data []byte) error {
		for _, q := range queues {
			q <- packet{id, data}
		}
		return nil
	}
}
func (r *run) nativeRedis() {
	r.publish = func(id string, data []byte) error {
		return r.client.XAdd(r.ctx, &redis.XAddArgs{Stream: r.key, Values: []any{"id", id, "data", data}}).Err()
	}
	for g := range r.groups() {
		check(r.client.XGroupCreateMkStream(r.ctx, r.key, groups[g], "0").Err())
		for w := range r.Workers {
			r.worker(func() {
				args := redis.XReadGroupArgs{Group: groups[g], Consumer: "c" + strconv.Itoa(w), Streams: []string{r.key, ">"}, Block: block, Count: 1}
				for r.ctx.Err() == nil {
					entries, err := r.client.XReadGroup(r.ctx, &args).Result()
					if r.ctx.Err() != nil {
						return
					}
					if errors.Is(err, redis.Nil) {
						continue
					}
					check(err)
					start := time.Now()
					item := entries[0].Messages[0]
					id := number(item.Values["id"].(string))
					require(r.handle(id, g, w%2, []byte(item.Values["data"].(string))), "no native retry")
					n, err := r.client.XAck(r.ctx, r.key, groups[g], item.ID).Result()
					check(err)
					require(n == 1, "unmatched native XACK")
					r.finish(event{id, g, start, time.Now()})
				}
			})
		}
	}
}
