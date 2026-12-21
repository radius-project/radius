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

package awsapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// requireUnconfirmed requires err to be a failure whose outcome is unknown, throttled as throttled, whose message
// contains text.
func requireUnconfirmed(t *testing.T, err error, throttled bool, text string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.False(t, failure.ClientError)
	require.Equal(t, throttled, failure.Throttled)
	require.Contains(t, failure.Message, "Deploy again")
	require.Contains(t, failure.Message, text)
}

func Test_Confirm(t *testing.T) {
	want := map[string]any{"Name": "a"}
	shown := func(got map[string]any) bool { return got["Name"] == "a" }
	noWait := func(context.Context, time.Duration) {}
	reads := 0
	waits := []time.Duration{}
	wait := func(_ context.Context, d time.Duration) { waits = append(waits, d) }

	t.Run("stops once a read shows the change", func(t *testing.T) {
		reads, waits = 0, nil
		require.NoError(t, Confirm(t.Context(), wait, 5, time.Second, "the thing", func(context.Context) (map[string]any, error) {
			reads++
			if reads < 3 {
				return nil, native.ErrNotFound
			}
			return want, nil
		}, shown))
		require.Equal(t, 3, reads)
		require.Equal(t, []time.Duration{time.Second, time.Second}, waits)
	})

	t.Run("fails with an unknown outcome after every read", func(t *testing.T) {
		reads = 0
		err := Confirm(t.Context(), noWait, 20, 500*time.Millisecond, `the thing "a"`, func(context.Context) (map[string]any, error) {
			reads++
			return map[string]any{"Name": "other"}, nil
		}, shown)
		require.Equal(t, 20, reads)
		requireUnconfirmed(t, err, false, `AWS accepted the change to the thing "a", but no read showed it within 10s`)
	})

	t.Run("reads again after a read that fails, and names the last error", func(t *testing.T) {
		reads = 0
		err := Confirm(t.Context(), noWait, 5, time.Second, "the thing", func(context.Context) (map[string]any, error) {
			reads++
			return nil, errors.New("read down")
		}, shown)
		require.Equal(t, 5, reads)
		requireUnconfirmed(t, err, false, "The last read failed: read down")
	})

	t.Run("is throttled when AWS throttled the last read", func(t *testing.T) {
		reads = 0
		err := Confirm(t.Context(), noWait, 5, time.Second, "the thing", func(context.Context) (map[string]any, error) {
			reads++
			return nil, response(http.StatusTooManyRequests, &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down"})
		}, shown)
		require.Equal(t, 5, reads)
		requireUnconfirmed(t, err, true, "ThrottlingException")
	})

	t.Run("never reads once the request ends", func(t *testing.T) {
		for _, cancelAfter := range []int{0, 1, 3} {
			ctx, cancel := context.WithCancel(t.Context())
			if cancelAfter == 0 {
				cancel()
			}
			reads = 0
			err := Confirm(ctx, Sleep, 5, time.Millisecond, "the thing", func(context.Context) (map[string]any, error) {
				reads++
				if reads == cancelAfter {
					cancel()
				}
				return nil, native.ErrNotFound
			}, shown)
			cancel()
			require.Equal(t, cancelAfter, reads, "no read after the request ends")
			requireUnconfirmed(t, err, false, context.Canceled.Error())
		}
	})
}

func Test_Sleep(t *testing.T) {
	start := time.Now()
	Sleep(t.Context(), time.Millisecond)
	require.GreaterOrEqual(t, time.Since(start), time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start = time.Now()
	Sleep(ctx, time.Hour)
	require.Less(t, time.Since(start), time.Minute, "Sleep returns when the request ends")
}
