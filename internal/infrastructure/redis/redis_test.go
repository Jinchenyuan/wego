package redis

import (
	"context"
	"errors"
	"testing"

	"github.com/redis/go-redis/v9"
)

type rejectPing struct{ err error }

func (h rejectPing) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h rejectPing) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h rejectPing) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "ping" {
			return h.err
		}
		return next(ctx, cmd)
	}
}

func TestOpenInstallsHookBeforePing(t *testing.T) {
	failure := errors.New("ping rejected")
	client, err := Open(Config{Addr: "127.0.0.1:0"}, rejectPing{failure})
	if client != nil {
		client.Close()
		t.Fatal("returned a client after a failed ping")
	}
	if !errors.Is(err, failure) {
		t.Fatalf("expected ping rejection, got %v", err)
	}
}
