package redisstream

import (
	"context"
	"testing"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

// Keep command construction and decoder costs separate from network latency.
// Use the normal go-redis command path but stop at the client hook.
func BenchmarkMessageFields(b *testing.B) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	defer client.Close()
	var args []any
	client.AddHook(faultHook{process: func(redis.ProcessHook) redis.ProcessHook {
		return func(_ context.Context, cmd redis.Cmder) error {
			args = cmd.Args()
			return nil
		}
	}})
	stream, err := New(client)
	if err != nil {
		b.Fatal(err)
	}
	svc, err := messaging.New(messaging.WithStream(stream))
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{"nil", nil},
		{"empty", map[string]string{}},
		{"populated", map[string]string{"tenant": "one", "trace": "two"}},
	} {
		msg := messaging.Message{MessageID: "id", Data: make([]byte, 128), Headers: tc.headers}
		b.Run("Publish/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := svc.Publish(b.Context(), "orders", msg); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("Decode/"+tc.name, func(b *testing.B) {
			if _, err := svc.Publish(b.Context(), "orders", msg); err != nil {
				b.Fatal(err)
			}
			headers := args[12]
			if encoded, ok := headers.([]byte); ok {
				headers = string(encoded)
			}
			values := []any{msg.MessageID, "", "", string(msg.Data), headers, "1760000000000000000"}
			cfg := messaging.ConsumerConfig{Topic: "orders", Group: "g"}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := decodeFields("1-0", cfg, 1, values); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
