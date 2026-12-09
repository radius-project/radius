/*
Copyright 2023 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package awsproxy

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// pausingClock makes records.Sleep move records.Now ahead instead of waiting, until the test ends, and records each
// pause.
type pausingClock struct {
	mu     sync.Mutex
	at     time.Time
	pauses []time.Duration
}

func usePausingClock(t *testing.T) *pausingClock {
	c := &pausingClock{at: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	now, sleep := records.Now, records.Sleep
	t.Cleanup(func() { records.Now, records.Sleep = now, sleep })
	records.Now = func() time.Time {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.at
	}
	records.Sleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.at = c.at.Add(d)
		c.pauses = append(c.pauses, d)
		return nil
	}
	return c
}

func (c *pausingClock) total() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := time.Duration(0)
	for _, p := range c.pauses {
		total += p
	}
	return total
}

func Test_lookUntilShown(t *testing.T) {
	request := func(window time.Duration) *request {
		h := nativefake.New("AWS::Test::Late", awsfake.NewCloudControl())
		h.Opts.CreateVisibility = window
		return &request{handler: h}
	}

	t.Run("finds the create once AWS shows it", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		looks := 0
		found, unseen, err := lookUntilShown(t.Context(), request(30*time.Second), &sent, func() (bool, error) {
			looks++
			return looks == 4, nil
		})
		require.NoError(t, err)
		require.True(t, found)
		require.Zero(t, unseen)
		require.Len(t, c.pauses, 3)
		for i, p := range c.pauses {
			full := min(firstLookPause<<i, maxLookPause)
			require.GreaterOrEqual(t, p, full/2, "pause %d is jittered from half", i)
			require.LessOrEqual(t, p, full, "pause %d is at most its full length", i)
		}
	})

	t.Run("past the window, a miss is final at once", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now().Add(-time.Hour)
		for _, at := range []*time.Time{&sent, nil} {
			looks := 0
			found, unseen, err := lookUntilShown(t.Context(), request(30*time.Second), at, func() (bool, error) {
				looks++
				return false, nil
			})
			require.NoError(t, err)
			require.False(t, found)
			require.Zero(t, unseen)
			require.Equal(t, 1, looks)
		}
		require.Empty(t, c.pauses)
	})

	t.Run("a window the request can wait out", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		found, unseen, err := lookUntilShown(t.Context(), request(10*time.Second), &sent, func() (bool, error) { return false, nil })
		require.NoError(t, err)
		require.False(t, found)
		require.Zero(t, unseen, "the request looked for the whole window, so AWS must show the create by now")
		require.Equal(t, 10*time.Second+records.ClockSkew, c.total())
	})

	t.Run("a window longer than the budget", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		window := 2 * time.Minute
		found, unseen, err := lookUntilShown(t.Context(), request(window), &sent, func() (bool, error) { return false, nil })
		require.NoError(t, err)
		require.False(t, found)
		require.LessOrEqual(t, c.total(), CreateLookBudget, "the request waits no longer than its budget")
		require.Greater(t, c.total(), CreateLookBudget-maxLookPause, "the request uses its budget")
		require.Equal(t, window+records.ClockSkew-c.total(), unseen)
	})

	t.Run("an error ends it", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		failed := errors.New("list failed")
		_, _, err := lookUntilShown(t.Context(), request(time.Minute), &sent, func() (bool, error) { return false, failed })
		require.ErrorIs(t, err, failed)
		require.Empty(t, c.pauses)
	})

	t.Run("the request ends", func(t *testing.T) {
		usePausingClock(t)
		sent := records.Now()
		ctx, cancel := context.WithCancel(t.Context())
		looks := 0
		_, _, err := lookUntilShown(ctx, request(time.Minute), &sent, func() (bool, error) {
			looks++
			cancel()
			return false, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, looks)
	})
}

func Test_notShownYet(t *testing.T) {
	id, err := resources.ParseResource("/planes/aws/aws/accounts/1234/regions/us-west-2/providers/AWS.Test/Late/app")
	require.NoError(t, err)
	resp, ok := notShownYet(&request{id: id}, "Delete", 1500*time.Millisecond).(*armrpc_rest.ConflictResponse)
	require.True(t, ok)
	require.Equal(t, `AWS may not show the AWS resource "app" yet, because UCP sent its create moments ago, so UCP can't tell whether the create reached AWS. UCP changed nothing. Delete again in 2 seconds.`, resp.Body.Error.Message)
}
