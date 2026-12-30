package redisstream

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

// DeadLetter contains an immutable snapshot of the original event and its
// final delivery. ID is the dead-letter stream ID, distinct from EntryID.
type DeadLetter struct {
	ID       string
	Delivery messaging.Delivery
	Reason   string
	FailedAt time.Time
}

// DeadLetters reads up to limit dead letters in ascending ID order. Pass an
// empty afterID for the first page, then the last ID from the previous page.
// An empty group selects failures from private subscriptions on the topic.
func (s *Stream) DeadLetters(ctx context.Context, topic, group, afterID string, limit int) ([]DeadLetter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	topic, group = normalize(topic), normalize(group)
	if topic == "" {
		return nil, messaging.ErrInvalidTopic
	}
	if limit <= 0 {
		return nil, messaging.ErrInvalidReceiveLimit
	}
	start := "-"
	if afterID != "" {
		ms, seq, ok := strings.Cut(afterID, "-")
		_, e1 := strconv.ParseUint(ms, 10, 64)
		_, e2 := strconv.ParseUint(seq, 10, 64)
		if !ok || e1 != nil || e2 != nil {
			return nil, fmt.Errorf("%w: invalid dead-letter cursor", messaging.ErrInvalidOption)
		}
		start = "(" + afterID
	}
	rows, err := s.client.XRangeN(ctx, deadLetterKey(s.key(topic), group), start, "+", int64(limit)).Result()
	if err != nil {
		return nil, err
	}
	page := make([]DeadLetter, 0, len(rows))
	for _, row := range rows {
		item, err := decodeDeadLetter(row, topic, group)
		if err != nil {
			return nil, err
		}
		page = append(page, item)
	}
	return page, nil
}

func decodeDeadLetter(row redis.XMessage, topic, group string) (DeadLetter, error) {
	v := row.Values
	src, _ := v["source"].(string)
	name, _ := v["consumer"].(string)
	reason, ok := v["reason"].(string)
	attempt, _ := v["attempt"].(string)
	failed, _ := v["failed"].(string)
	n, e1 := strconv.Atoi(attempt)
	ms, e2 := strconv.ParseInt(failed, 10, 64)
	if src == "" || name == "" || !ok || e1 != nil || e2 != nil || v["topic"] != topic || v["group"] != group {
		return DeadLetter{}, fmt.Errorf("%w: malformed dead letter %s", messaging.ErrInvalidDelivery, row.ID)
	}
	d, err := decodeDelivery(redis.XMessage{ID: src, Values: v}, messaging.ConsumerConfig{
		Topic: topic, Group: group, Consumer: name,
	}, n)
	if err != nil {
		return DeadLetter{}, err
	}
	return DeadLetter{ID: row.ID, Delivery: d, Reason: reason, FailedAt: time.UnixMilli(ms).UTC()}, nil
}
