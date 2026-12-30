package streamtest_test

import (
	"context"
	"testing"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	"github.com/Jinchenyuan/wego/messaging/streamtest"
)

// A custom backend may support only one delivery mode and no named groups.
// Reject requests outside its advertised capabilities to test the suite itself.
type limitedStream struct {
	messaging.Stream
	mode messaging.DeliveryMode
}

func (s limitedStream) Capabilities() messaging.Capabilities {
	return messaging.Capabilities{AtLeastOnce: s.mode == messaging.AtLeastOnce, AtMostOnce: s.mode == messaging.AtMostOnce}
}

func (s limitedStream) Subscribe(ctx context.Context, cfg messaging.ConsumerConfig) (messaging.Consumer, error) {
	if cfg.Group != "" || cfg.DeliveryMode != s.mode {
		return nil, messaging.ErrUnsupportedCapability
	}
	return s.Stream.Subscribe(ctx, cfg)
}

func TestLimitedCapabilities(t *testing.T) {
	for _, mode := range []messaging.DeliveryMode{messaging.AtLeastOnce, messaging.AtMostOnce} {
		streamtest.Run(t, func(t *testing.T) messaging.Stream {
			stream, err := memory.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stream.Close(context.Background()) })
			return limitedStream{Stream: stream, mode: mode}
		})
	}
}
