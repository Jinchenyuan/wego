// Package pubsub registers the Wego pubsub service with Mesa.
package pubsub

import (
	"errors"
	"slices"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/integration/redis"
	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/pubsub"
)

// Config applies named settings after native service options.
type Config struct {
	Name               string
	RetryPolicy        *pubsub.RetryPolicy
	StreamPrefix       string
	StreamMaxLen       int64
	StreamApproxMaxLen *bool
	StreamBlock        time.Duration
	StreamReadCount    int64
	DeadLetterEnabled  *bool
	DeadLetterSuffix   string
	Logger             *logger.Logger
	Options            []pubsub.Option
}

// WithConfig enables the component. Its dependencies may appear in any order.
func WithConfig(cfg Config) wego.Options {
	if cfg.RetryPolicy != nil {
		policy := *cfg.RetryPolicy
		policy.Backoff = slices.Clone(policy.Backoff)
		cfg.RetryPolicy = &policy
	}
	options := slices.Clip(cfg.buildOptions())
	return wego.WithComponentFactory(wego.ComponentFactory{
		Validate: func(has func(string) bool) error {
			var result error
			if !has(redis.ResourceName) {
				result = errors.Join(&wego.ConfigError{Field: "components.pubsub", Message: "requires redis.addr"}, pubsub.ErrRedisNotConfigured)
			}
			for _, opt := range options {
				if opt == nil {
					result = errors.Join(result, &wego.ConfigError{Field: "components.pubsub.options", Message: "nil option"})
					break
				}
			}
			return result
		},
		New: func(m *wego.Mesa) (wego.Component, error) {
			client, ok := redis.Client(m)
			if !ok {
				return nil, pubsub.ErrRedisNotConfigured
			}
			opts := append(options, pubsub.WithTelemetry(m.Telemetry, m.Metrics))
			return pubsub.NewService(client, opts...), nil
		},
	})
}

// Get returns the default service or the service registered under a custom name.
func Get(m *wego.Mesa, name ...string) (*pubsub.Service, bool) {
	return wego.GetComponentAs[*pubsub.Service](m, serviceName(name))
}

// MustGet panics if the requested service is unavailable.
func MustGet(m *wego.Mesa, name ...string) *pubsub.Service {
	return wego.MustGetComponentAs[*pubsub.Service](m, serviceName(name))
}

func serviceName(name []string) string {
	if len(name) > 0 {
		return name[0]
	}
	return "pubsub"
}

func (cfg Config) buildOptions() []pubsub.Option {
	options := append([]pubsub.Option(nil), cfg.Options...)
	if cfg.Name != "" {
		options = append(options, pubsub.WithName(cfg.Name))
	}
	if cfg.Logger != nil {
		options = append(options, pubsub.WithLogger(cfg.Logger))
	}
	if cfg.RetryPolicy != nil {
		options = append(options, pubsub.WithRetryPolicy(*cfg.RetryPolicy))
	}
	streamPolicy := pubsub.StreamPolicy{}
	hasStreamPolicy := false
	if cfg.StreamPrefix != "" {
		streamPolicy.Prefix = cfg.StreamPrefix
		hasStreamPolicy = true
	}
	if cfg.StreamMaxLen > 0 {
		streamPolicy.MaxLen = cfg.StreamMaxLen
		hasStreamPolicy = true
	}
	if cfg.StreamApproxMaxLen != nil {
		streamPolicy.ApproxMaxLen = *cfg.StreamApproxMaxLen
		hasStreamPolicy = true
	}
	if cfg.StreamBlock > 0 {
		streamPolicy.Block = cfg.StreamBlock
		hasStreamPolicy = true
	}
	if cfg.StreamReadCount > 0 {
		streamPolicy.ReadCount = cfg.StreamReadCount
		hasStreamPolicy = true
	}
	if hasStreamPolicy {
		options = append(options, pubsub.WithStreamPolicy(streamPolicy))
	}
	deadLetterPolicy := pubsub.DeadLetterPolicy{}
	hasDeadLetterPolicy := false
	if cfg.DeadLetterEnabled != nil {
		deadLetterPolicy.Enabled = *cfg.DeadLetterEnabled
		hasDeadLetterPolicy = true
	}
	if cfg.DeadLetterSuffix != "" {
		deadLetterPolicy.Suffix = cfg.DeadLetterSuffix
		hasDeadLetterPolicy = true
	}
	if hasDeadLetterPolicy {
		options = append(options, pubsub.WithDeadLetterPolicy(deadLetterPolicy))
	}
	return options
}
