package redisstream

import (
	"context"
	_ "embed"
	"strconv"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

//go:embed scripts/trim.lua
var trimSource string
var trimEntries = redis.NewScript(trimSource)

// TrimBefore removes entries older than before (by Redis stream ID) only
// up to the first unread or pending entry across all groups. With no groups
// it removes nothing. Returns the number of deleted entries.
func (s *Stream) TrimBefore(ctx context.Context, topic string, before time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	topic = normalize(topic)
	if topic == "" {
		return 0, messaging.ErrInvalidTopic
	}
	if before.UnixMilli() <= 0 {
		return 0, nil
	}
	cutoff := strconv.FormatInt(before.UnixMilli(), 10) + "-0"
	return trimEntries.Run(ctx, s.client, []string{s.key(topic)}, cutoff).Int64()
}
