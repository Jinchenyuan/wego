package streamtest_test

import (
	"context"
	"testing"

	ps "github.com/Jinchenyuan/wego/pubsub"
	"github.com/Jinchenyuan/wego/pubsub/stream/memory"
	"github.com/Jinchenyuan/wego/pubsub/streamtest"
)

// A custom backend may support only one delivery mode and no named groups.
// Reject requests outside its advertised capabilities to test the suite itself.
type limitedStream struct {
	ps.Stream
	mode ps.DeliveryMode
}

func (s limitedStream) Capabilities() ps.Capabilities {
	return ps.Capabilities{AtLeastOnce: s.mode == ps.AtLeastOnce, AtMostOnce: s.mode == ps.AtMostOnce}
}

func (s limitedStream) Subscribe(ctx context.Context, cfg ps.ConsumerConfig) (ps.Consumer, error) {
	if cfg.Group != "" || cfg.DeliveryMode != s.mode {
		return nil, ps.ErrUnsupportedCapability
	}
	return s.Stream.Subscribe(ctx, cfg)
}

func TestLimitedCapabilities(t *testing.T) {
	for _, mode := range []ps.DeliveryMode{ps.AtLeastOnce, ps.AtMostOnce} {
		streamtest.Run(t, func(t *testing.T) ps.Stream {
			stream, err := memory.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stream.Close(context.Background()) })
			return limitedStream{Stream: stream, mode: mode}
		})
	}
}
