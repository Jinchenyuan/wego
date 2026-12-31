// Package redisstream implements the Wego Messaging contract on Redis Streams.
// The application owns the Redis client and closes it after all consumers stop.
package redisstream

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
	"github.com/redis/go-redis/v9"
)

var (
	_ messaging.Stream        = (*Stream)(nil)
	_ messaging.HealthChecker = (*Stream)(nil)
)

// StartPosition applies only when a named group is first created.
type StartPosition uint8

const (
	// StartEarliest includes retained history.
	StartEarliest StartPosition = iota
	// StartLatest starts after the current tail.
	StartLatest
)

type options struct {
	prefix                string
	block, idle, interval time.Duration
	start                 StartPosition
}

// Option configures a Stream.
type Option func(*options)

// WithPrefix changes the namespace. Braces are reserved for cluster hash tags.
func WithPrefix(prefix string) Option {
	return func(o *options) { o.prefix = strings.TrimSpace(prefix) }
}

// WithBlock sets the maximum duration of each blocking read (default 200 ms).
func WithBlock(d time.Duration) Option { return func(o *options) { o.block = d } }

// WithIdleTimeout sets the minimum idle time for reclaiming a pending delivery.
// The runtime renews leases every third of this duration.
func WithIdleTimeout(d time.Duration) Option { return func(o *options) { o.idle = d } }

// WithClaimInterval sets the pause between recovery scans (default 5 seconds).
func WithClaimInterval(d time.Duration) Option { return func(o *options) { o.interval = d } }

// WithStartPosition selects the first read position of a new named group.
func WithStartPosition(p StartPosition) Option { return func(o *options) { o.start = p } }

// Stream is safe for concurrent use. Create it with New.
type Stream struct {
	client  redis.UniversalClient
	opts    options
	lastKey atomic.Pointer[topicKey]
}

type topicKey struct{ topic, key string }

// New validates settings without connecting to Redis. Use Ping to check connectivity.
func New(client redis.UniversalClient, opts ...Option) (*Stream, error) {
	if client == nil || (reflect.ValueOf(client).Kind() == reflect.Pointer && reflect.ValueOf(client).IsNil()) {
		return nil, fmt.Errorf("%w: Redis client required", messaging.ErrInvalidOption)
	}
	o, err := resolveOptions(opts)
	if err != nil {
		return nil, err
	}
	return &Stream{client: client, opts: o}, nil
}

// ValidateOptions checks stream settings without requiring a Redis client.
func ValidateOptions(opts ...Option) error {
	_, err := resolveOptions(opts)
	return err
}

func resolveOptions(opts []Option) (options, error) {
	o := options{prefix: "wego:messaging:v1", block: 200 * time.Millisecond, idle: time.Minute, interval: 5 * time.Second}
	for _, opt := range opts {
		if opt == nil {
			return options{}, messaging.ErrInvalidOption
		}
		opt(&o)
	}
	if o.prefix == "" || strings.ContainsAny(o.prefix, "{}") || o.block < time.Millisecond ||
		o.idle < time.Millisecond || o.interval < time.Millisecond || o.start > StartLatest {
		return options{}, messaging.ErrInvalidOption
	}
	return o, nil
}

// Capabilities reports backend features. Disk durability depends on Redis persistence.
func (*Stream) Capabilities() messaging.Capabilities {
	return messaging.Capabilities{Durable: true, ConsumerGroups: true, AtLeastOnce: true, AtMostOnce: true,
		DelayedRetry: true, DeadLetter: true, LeaseExtension: true}
}

// Ping checks the caller's Redis connection.
func (s *Stream) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.client.Ping(ctx).Err()
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Topics are encoded so user-supplied braces cannot alter key routing.
func (s *Stream) key(topic string) string {
	if last := s.lastKey.Load(); last != nil && last.topic == topic {
		return last.key
	}
	key := s.opts.prefix + ":{" + base64.RawURLEncoding.EncodeToString([]byte(topic)) + "}:stream"
	if len(topic) <= 128 {
		s.lastKey.Store(&topicKey{strings.Clone(topic), key})
	}
	return key
}

func init() { ownership.Register((*Stream).publishBorrowed) }

// Publish appends an event without trimming any group's unread or pending work.
func (s *Stream) Publish(ctx context.Context, topic string, msg messaging.Message) (string, error) {
	return s.publish(ctx, topic, msg, false)
}

func (s *Stream) publishBorrowed(ctx context.Context, topic string, msg messaging.Message, _ bool) (string, error) {
	return s.publish(ctx, topic, msg, true)
}

func (s *Stream) publish(ctx context.Context, topic string, msg messaging.Message, borrowed bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	topic = normalize(topic)
	if topic == "" {
		return "", messaging.ErrInvalidTopic
	}
	if msg.MessageID == "" || msg.Validate() != nil {
		return "", messaging.ErrInvalidMessage
	}
	// encoding/json replaces invalid UTF-8 silently. Reject it in text headers.
	for k, v := range msg.Headers {
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			return "", fmt.Errorf("%w: headers require UTF-8", messaging.ErrInvalidMessage)
		}
	}
	var headers any = "null"
	if len(msg.Headers) > 0 {
		encoded, err := json.Marshal(msg.Headers)
		if err != nil {
			return "", err
		}
		headers = encoded
	} else if msg.Headers != nil {
		headers = "{}"
	}
	// XAdd keeps the byte slice in its arguments. Hooks and custom
	// clients may retain the command even when the write fails.
	if borrowed {
		msg.Data = slices.Clone(msg.Data)
	}
	key := s.key(topic)
	args := []any{"xadd", key, "*", "id", msg.MessageID, "key", msg.Key, "type", msg.Type,
		"data", msg.Data, "headers", headers, "published", time.Now().UnixNano()}
	var err error
	switch s.client.(type) {
	case *redis.Client, *redis.ClusterClient, *redis.Ring:
		// Build the fixed command once. Process still runs the client's hooks.
		err = s.client.Process(ctx, redis.NewStringCmd(ctx, args...))
	default:
		// Decorators can override XAdd independently of Process.
		err = s.client.XAdd(ctx, &redis.XAddArgs{Stream: key, Values: args[3:]}).Err()
	}
	if err != nil {
		return "", err
	}
	return msg.MessageID, nil
}

//go:embed scripts/open.lua
var openSource string
var openGroup = redis.NewScript(openSource)

// Subscribe joins a persistent named group or creates a private live subscription.
func (s *Stream) Subscribe(ctx context.Context, cfg messaging.ConsumerConfig) (messaging.Consumer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg.Topic, cfg.Group = normalize(cfg.Topic), normalize(cfg.Group)
	cfg.Consumer = strings.TrimSpace(cfg.Consumer)
	if cfg.Topic == "" {
		return nil, messaging.ErrInvalidTopic
	}
	if cfg.DeliveryMode != messaging.AtLeastOnce && cfg.DeliveryMode != messaging.AtMostOnce {
		return nil, messaging.ErrInvalidDeliveryMode
	}
	token := rand.Text()
	if cfg.Consumer == "" {
		cfg.Consumer = token
	}
	key := s.key(cfg.Topic)
	group, start := "g:"+cfg.Group, "0-0"
	if s.opts.start == StartLatest {
		start = "$"
	}
	if cfg.Group == "" {
		group, start = "tmp:"+token, "$"
	}
	ok, err := openGroup.Run(ctx, s.client, []string{key, key + ":modes"}, group, start, strconv.Itoa(int(cfg.DeliveryMode))).Int()
	if err != nil {
		return nil, err
	}
	if ok != 1 {
		return nil, messaging.ErrInvalidDeliveryMode
	}
	// The schedule and leases belong to the physical group. Private groups
	// share a queryable dead-letter stream for the public empty group.
	groupKey := physicalGroupKey(key, group)
	life, cancel := context.WithCancel(context.Background())
	return &consumer{stream: s, cfg: cfg, key: key, group: group, owner: "c:" + token,
		keys: []string{key, groupKey + ":delays", groupKey + ":leases", deadLetterKey(key, cfg.Group)},
		life: life, cancel: cancel, gate: make(chan struct{}, 1), cursor: "0-0"}, nil
}

func physicalGroupKey(key, physical string) string {
	return key + ":group:" + encodeGroup(physical)
}

func encodeGroup(group string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(group))
}

func deadLetterKey(key, group string) string {
	return key + ":dlq:" + encodeGroup(group)
}

// GroupStats reads a named group's backlog in one pipeline. Redis includes
// scheduled retries in Pending. An unknown Redis lag is returned as -1.
func (s *Stream) GroupStats(ctx context.Context, topic, group string) (messaging.GroupStats, error) {
	if err := ctx.Err(); err != nil {
		return messaging.GroupStats{}, err
	}
	topic, group = normalize(topic), normalize(group)
	if topic == "" || group == "" {
		return messaging.GroupStats{}, messaging.ErrGroupNotFound
	}
	key, physical := s.key(topic), "g:"+group
	var groups *redis.XInfoGroupsCmd
	var delayed, dead *redis.IntCmd
	_, err := s.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		groups = pipe.XInfoGroups(ctx, key)
		delayed = pipe.ZCard(ctx, physicalGroupKey(key, physical)+":delays")
		dead = pipe.XLen(ctx, deadLetterKey(key, group))
		return nil
	})
	if err != nil {
		return messaging.GroupStats{}, err
	}
	for _, g := range groups.Val() {
		if g.Name == physical {
			return messaging.GroupStats{Lag: g.Lag, Pending: g.Pending, Delayed: delayed.Val(), DeadLetters: dead.Val()}, nil
		}
	}
	return messaging.GroupStats{}, messaging.ErrGroupNotFound
}
