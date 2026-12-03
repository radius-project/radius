package retry

import (
	"context"
	"time"

	"github.com/sethvargo/go-retry"
)

const (
	defaultInterval   = 1 * time.Second
	defaultMaxRetries = 10

	// DefaultMaxDuration is the MaxDuration of the default retryer.
	DefaultMaxDuration = 60 * time.Second
)

// RetryConfig is the configuration for a retry operation.
type RetryConfig struct {
	// BackoffStrategy is the backoff strategy to use.
	BackoffStrategy retry.Backoff

	// MaxDuration limits how long after a RetryFunc call begins a new attempt can start. It does not cancel an
	// attempt that is still running, and the call returns the last attempt's error. Zero means no limit.
	MaxDuration time.Duration
}

// Retryer is a utility for retrying functions.
type Retryer struct {
	config *RetryConfig
}

// NewNoOpRetryer creates a new Retryer that does not retry.
// This is useful for testing.
func NewNoOpRetryer() *Retryer {
	b := retry.NewConstant(1 * time.Second)
	b = retry.WithMaxRetries(0, b)

	return NewRetryer(&RetryConfig{
		BackoffStrategy: b,
	})
}

// DefaultBackoffStrategy returns the default backoff strategy.
// The default backoff strategy is an exponential backoff with:
// - 1 second initial interval
// - 10 maximum retries
//
// It does not limit the total time. Set RetryConfig.MaxDuration for that.
func DefaultBackoffStrategy() retry.Backoff {
	b := retry.NewExponential(defaultInterval)
	b = retry.WithMaxRetries(defaultMaxRetries, b)

	return b
}

// NewDefaultRetryer creates a new Retryer with the default configuration.
// The default configuration is an exponential backoff with a maximum duration and maximum retries.
func NewDefaultRetryer() *Retryer {
	return NewRetryer(nil)
}

// NewRetryer creates a new Retryer with the given configuration.
// If either the config or config.BackoffStrategy are nil,
// the default configuration is used.
// The default configuration is an exponential backoff with a maximum duration and maximum retries.
func NewRetryer(config *RetryConfig) *Retryer {
	retryConfig := &RetryConfig{}

	if config != nil && config.BackoffStrategy != nil {
		retryConfig.BackoffStrategy = config.BackoffStrategy
		retryConfig.MaxDuration = config.MaxDuration
	} else {
		retryConfig.BackoffStrategy = DefaultBackoffStrategy()
		retryConfig.MaxDuration = DefaultMaxDuration
	}

	return &Retryer{
		config: retryConfig,
	}
}

// RetryFunc retries the given function with the backoff strategy.
// A Retryer can be shared: each call counts its own retries and its own MaxDuration.
func (r *Retryer) RetryFunc(ctx context.Context, f func(ctx context.Context) error) error {
	b := r.config.BackoffStrategy
	if r.config.MaxDuration > 0 {
		b = withMaxDuration(time.Now(), r.config.MaxDuration, b)
	}
	return retry.Do(ctx, b, f)
}

// withMaxDuration stops the backoff once maxDuration has passed since start, and shortens a wait that would end
// after that. It replaces go-retry's WithMaxDuration, which v0.7 removed in favor of a context deadline. A deadline
// would also cancel an attempt that is still running.
func withMaxDuration(start time.Time, maxDuration time.Duration, next retry.Backoff) retry.Backoff {
	return func(attempt uint64) (time.Duration, bool) {
		remaining := maxDuration - time.Since(start)
		if remaining <= 0 {
			return 0, true
		}

		val, stop := next(attempt)
		if stop {
			return 0, true
		}

		return min(val, remaining), false
	}
}

// RetryableError marks an error as retryable.
func RetryableError(err error) error {
	return retry.RetryableError(err)
}
