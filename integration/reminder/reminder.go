// Package reminder registers the Wego reminder service with Mesa.
package reminder

import (
	"errors"
	"slices"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/integration/postgres"
	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/reminder"
	"github.com/Jinchenyuan/wego/rpc"
)

var (
	ErrDBNotConfigured       = errors.New("reminder db is not configured")
	ErrNotifierNotConfigured = errors.New("reminder notifier is not configured")
)

// Config applies named settings after native service options.
type Config struct {
	Notifier            reminder.Notifier
	Name                string
	PollInterval        time.Duration
	BatchSize           int
	DispatchConcurrency int
	ProcessingTTL       time.Duration
	RetryDelays         []time.Duration
	Logger              *logger.Logger
	Options             []reminder.Option
}

// WithConfig enables the component. Its dependencies may appear in any order.
func WithConfig(cfg Config) wego.Options {
	cfg.RetryDelays = slices.Clone(cfg.RetryDelays)
	options := slices.Clip(cfg.buildOptions())
	return wego.WithComponentFactory(wego.ComponentFactory{
		Validate: func(has func(string) bool) error {
			var result error
			if !has(postgres.ResourceName) {
				result = errors.Join(result, &wego.ConfigError{Field: "components.reminder", Message: "requires postgres_dsn"}, ErrDBNotConfigured)
			}
			if rpc.IsNil(cfg.Notifier) {
				result = errors.Join(result, &wego.ConfigError{Field: "components.reminder.notifier", Message: "is required"}, ErrNotifierNotConfigured)
			}
			if cfg.DispatchConcurrency < 0 {
				result = errors.Join(result, &wego.ConfigError{Field: "components.reminder.dispatch_concurrency", Message: "must not be negative"})
			}
			for _, opt := range options {
				if opt == nil {
					result = errors.Join(result, &wego.ConfigError{Field: "components.reminder.options", Message: "nil option"})
					break
				}
			}
			return result
		},
		New: func(m *wego.Mesa) (wego.Component, error) {
			db, ok := postgres.DB(m)
			if !ok {
				return nil, ErrDBNotConfigured
			}
			opts := append(options, reminder.WithTelemetry(m.Telemetry, m.Metrics))
			return reminder.NewService(db, cfg.Notifier, opts...), nil
		},
	})
}

// Get returns the default service or the service registered under a custom name.
func Get(m *wego.Mesa, name ...string) (*reminder.Service, bool) {
	return wego.GetComponentAs[*reminder.Service](m, serviceName(name))
}

// MustGet panics if the requested service is unavailable.
func MustGet(m *wego.Mesa, name ...string) *reminder.Service {
	return wego.MustGetComponentAs[*reminder.Service](m, serviceName(name))
}

func serviceName(name []string) string {
	if len(name) > 0 {
		return name[0]
	}
	return "reminder"
}

func (cfg Config) buildOptions() []reminder.Option {
	options := append([]reminder.Option(nil), cfg.Options...)
	if cfg.Name != "" {
		options = append(options, reminder.WithName(cfg.Name))
	}
	if cfg.PollInterval > 0 {
		options = append(options, reminder.WithPollInterval(cfg.PollInterval))
	}
	if cfg.BatchSize > 0 {
		options = append(options, reminder.WithBatchSize(cfg.BatchSize))
	}
	if cfg.DispatchConcurrency > 0 {
		options = append(options, reminder.WithDispatchConcurrency(cfg.DispatchConcurrency))
	}
	if cfg.ProcessingTTL > 0 {
		options = append(options, reminder.WithProcessingTTL(cfg.ProcessingTTL))
	}
	if len(cfg.RetryDelays) > 0 {
		options = append(options, reminder.WithRetryDelays(cfg.RetryDelays...))
	}
	if cfg.Logger != nil {
		options = append(options, reminder.WithLogger(cfg.Logger))
	}
	return options
}
