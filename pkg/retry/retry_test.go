package retry

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	goretry "github.com/sethvargo/go-retry"
	"github.com/stretchr/testify/require"
)

func TestNewNoOpRetryer(t *testing.T) {
	retryer := NewNoOpRetryer()
	require.NotNil(t, retryer)
	require.NotNil(t, retryer.config)
	require.NotNil(t, retryer.config.BackoffStrategy)

	expectedBackoffStrategy := goretry.NewConstant(time.Second * 1)
	expectedBackoffStrategy = goretry.WithMaxRetries(0, expectedBackoffStrategy)

	require.IsType(t, expectedBackoffStrategy, retryer.config.BackoffStrategy)
}

func TestDefaultBackoffStrategy(t *testing.T) {
	backoff := DefaultBackoffStrategy()
	require.NotNil(t, backoff)
}

func TestNewDefaultRetryer(t *testing.T) {
	retryer := NewDefaultRetryer()
	require.NotNil(t, retryer)
	require.NotNil(t, retryer.config)
	require.NotNil(t, retryer.config.BackoffStrategy)

	expectedBackoffStrategy := goretry.NewConstant(time.Second * 1)
	expectedBackoffStrategy = goretry.WithMaxRetries(0, expectedBackoffStrategy)

	require.IsType(t, expectedBackoffStrategy, retryer.config.BackoffStrategy)
}

func TestNewRetryer(t *testing.T) {
	config := &RetryConfig{
		BackoffStrategy: goretry.NewConstant(1 * time.Second),
	}
	retryer := NewRetryer(config)
	require.NotNil(t, retryer)
	require.NotNil(t, retryer.config)

	retryer = NewRetryer(nil)
	require.NotNil(t, retryer)
	require.NotNil(t, retryer.config)
	require.NotNil(t, retryer.config.BackoffStrategy)

	config = &RetryConfig{}
	retryer = NewRetryer(config)
	require.NotNil(t, retryer)
	require.NotNil(t, retryer.config)
	require.NotNil(t, retryer.config.BackoffStrategy)
}

func TestRetryer_RetryFunc(t *testing.T) {
	retryer := NewDefaultRetryer()
	ctx := t.Context()

	// Test successful function
	err := retryer.RetryFunc(ctx, func(ctx context.Context) error {
		return nil
	})
	require.NoError(t, err)

	// Test retryable error
	retryCount := 0
	err = retryer.RetryFunc(ctx, func(ctx context.Context) error {
		retryCount++
		if retryCount < 3 {
			return RetryableError(errors.New("retryable error"))
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 3, retryCount)

	// Test non-retryable error
	err = retryer.RetryFunc(ctx, func(ctx context.Context) error {
		return errors.New("non-retryable error")
	})
	require.Error(t, err)
}

func TestRetryer_RetryFunc_MaxDuration(t *testing.T) {
	t.Run("no attempt starts after MaxDuration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			retryer := NewRetryer(&RetryConfig{BackoffStrategy: goretry.WithMaxRetries(10, goretry.NewConstant(10*time.Second)), MaxDuration: 25 * time.Second})
			attemptErr := errors.New("attempt failed")
			var starts []time.Duration
			start := time.Now()
			err := retryer.RetryFunc(t.Context(), func(ctx context.Context) error {
				starts = append(starts, time.Since(start))
				return RetryableError(attemptErr)
			})
			require.Equal(t, attemptErr, err, "the call must return the last attempt's error, not a context error")
			require.Equal(t, []time.Duration{0, 10 * time.Second, 20 * time.Second, 25 * time.Second}, starts, "the last wait must end at MaxDuration")
		})
	})

	t.Run("a running attempt is not canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			retryer := NewRetryer(&RetryConfig{BackoffStrategy: goretry.NewConstant(time.Second), MaxDuration: 5 * time.Second})
			attempts := 0
			err := retryer.RetryFunc(t.Context(), func(ctx context.Context) error {
				attempts++
				time.Sleep(time.Minute)
				return ctx.Err()
			})
			require.NoError(t, err)
			require.Equal(t, 1, attempts)
		})
	})

	t.Run("zero means no limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			retryer := NewRetryer(&RetryConfig{BackoffStrategy: goretry.WithMaxRetries(3, goretry.NewConstant(time.Hour))})
			attempts := 0
			start := time.Now()
			err := retryer.RetryFunc(t.Context(), func(ctx context.Context) error {
				attempts++
				return RetryableError(errors.New("attempt failed"))
			})
			require.Error(t, err)
			require.Equal(t, 4, attempts)
			require.Equal(t, 3*time.Hour, time.Since(start))
		})
	})
}

// A shared default retryer gives every call its own ten retries and its own 60 second limit.
func TestRetryer_RetryFunc_SharedDefaultRetryer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retryer := NewDefaultRetryer()
		for call := range 2 {
			attempts := 0
			start := time.Now()
			err := retryer.RetryFunc(t.Context(), func(ctx context.Context) error {
				attempts++
				return RetryableError(errors.New("not found"))
			})
			require.EqualError(t, err, "not found")
			// Waits of 1, 2, 4, 8, and 16 seconds, then 29 seconds instead of 32 to end at 60 seconds.
			require.Equal(t, 7, attempts, "call %d", call)
			require.Equal(t, DefaultMaxDuration, time.Since(start), "call %d", call)
		}
	})
}
