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
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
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
		found, unseen, err := lookUntilShown(t.Context(), request(30*time.Second), &sent, func(context.Context) (bool, error) {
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
			found, unseen, err := lookUntilShown(t.Context(), request(30*time.Second), at, func(context.Context) (bool, error) {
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
		found, unseen, err := lookUntilShown(t.Context(), request(10*time.Second), &sent, func(context.Context) (bool, error) { return false, nil })
		require.NoError(t, err)
		require.False(t, found)
		require.Zero(t, unseen, "the request looked for the whole window, so AWS must show the create by now")
		require.Equal(t, 10*time.Second+records.ClockSkew, c.total())
	})

	t.Run("a window longer than the budget", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		window := 2 * time.Minute
		found, unseen, err := lookUntilShown(t.Context(), request(window), &sent, func(context.Context) (bool, error) { return false, nil })
		require.NoError(t, err)
		require.False(t, found)
		require.LessOrEqual(t, c.total(), CreateLookBudget, "the request waits no longer than its budget")
		require.Greater(t, c.total(), CreateLookBudget-maxLookPause, "the request uses its budget")
		require.Equal(t, max(window+records.ClockSkew-c.total(), time.Second), unseen)
	})

	t.Run("an error ends it", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		failed := errors.New("list failed")
		_, _, err := lookUntilShown(t.Context(), request(time.Minute), &sent, func(context.Context) (bool, error) { return false, failed })
		require.ErrorIs(t, err, failed)
		require.Empty(t, c.pauses)
	})

	t.Run("the request ends", func(t *testing.T) {
		usePausingClock(t)
		sent := records.Now()
		ctx, cancel := context.WithCancel(t.Context())
		looks := 0
		_, _, err := lookUntilShown(ctx, request(time.Minute), &sent, func(context.Context) (bool, error) {
			looks++
			cancel()
			return false, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, looks)
	})
	t.Run("a miss that began inside the window and returned after it", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		window := 30 * time.Second
		looks := 0
		found, unseen, err := lookUntilShown(t.Context(), request(window), &sent, func(context.Context) (bool, error) {
			looks++
			if looks == 1 {
				// The lookup takes until after the window.
				c.at = c.at.Add(window + records.ClockSkew + time.Second)
			}
			return false, nil
		})
		require.NoError(t, err)
		require.False(t, found)
		require.Zero(t, unseen)
		require.Equal(t, 2, looks, "a miss is final only from a lookup that began after the window")
		require.Equal(t, []time.Duration{0}, c.pauses)
	})

	t.Run("a request shares one budget over every lookup", func(t *testing.T) {
		c := usePausingClock(t)
		sent := records.Now()
		r := request(2 * time.Minute)
		for range 3 {
			_, unseen, err := lookUntilShown(t.Context(), r, &sent, func(context.Context) (bool, error) { return false, nil })
			require.NoError(t, err)
			require.Positive(t, unseen)
		}
		require.LessOrEqual(t, c.total(), CreateLookBudget, "Find, Progress, and a read share the budget")
	})

	t.Run("a lookup after the first runs with the rest of the budget", func(t *testing.T) {
		usePausingClock(t)
		sent := records.Now()
		r := request(2 * time.Minute)
		r.lookSpent = CreateLookBudget - 2*time.Second
		looks := 0
		found, unseen, err := lookUntilShown(t.Context(), r, &sent, func(ctx context.Context) (bool, error) {
			looks++
			if looks == 1 {
				_, ok := ctx.Deadline()
				require.False(t, ok, "the first lookup has no deadline")
				return false, nil
			}
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, time.Until(deadline), 2*time.Second)
			<-ctx.Done()
			return false, ctx.Err()
		})
		require.NoError(t, err, "a lookup that runs out of the budget is a miss UCP can't decide")
		require.False(t, found)
		require.GreaterOrEqual(t, unseen, time.Second)
		require.Equal(t, 2, looks)
	})
}

func Test_notShownYet(t *testing.T) {
	id, err := resources.ParseResource("/planes/aws/aws/accounts/1234/regions/us-west-2/providers/AWS.Test/Late/app")
	require.NoError(t, err)
	resp, ok := notShownYet(&request{id: id}, "Delete", 1500*time.Millisecond).(*armrpc_rest.ConflictResponse)
	require.True(t, ok)
	require.Equal(t, `AWS may not show the AWS resource "app" yet, because UCP sent its create moments ago, so UCP can't tell whether the create reached AWS. UCP changed nothing. Delete again in 2 seconds.`, resp.Body.Error.Message)
}

// readsLate is a handler whose reads don't show the resource, while its Progress does, as a describe that lags behind
// a list.
type readsLate struct {
	*nativefake.Handler
}

func (h readsLate) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	return nil, native.ErrNotFound
}

// Test_Native_NotShownYet checks that, within the handler's CreateVisibility since UCP sent the create, a PUT or DELETE
// doesn't take a resource AWS doesn't show as one it never got or one deleted outside Radius: it gets 409, keeps the
// record, and sends nothing. Once the window passes, it does as before.
func Test_Native_NotShownYet(t *testing.T) {
	const window = time.Minute
	pastWindow := window + records.ClockSkew

	requireNotShown := func(t *testing.T, resp response, again string) {
		t.Helper()
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), again+" again in")
	}

	for _, tt := range []struct {
		name     string
		recovery native.Recovery
		path     string
	}{
		{"identifier", native.RecoverByIdentifier, nativePath},
		{"search", native.RecoverBySearch, assignedPath},
	} {
		t.Run(tt.name+": a lost create that never reached AWS", func(t *testing.T) {
			c := usePausingClock(t)
			h := newNativeHarness(t)
			fake, properties := h.fake, nativeProperties(1)
			if tt.path == assignedPath {
				fake, properties = h.assigned, map[string]any{"Size": 1}
			}
			fake.Opts.Recovery = tt.recovery
			fake.Opts.CreateVisibility = window
			h.failCreate(fake, tt.path, properties)

			requireNotShown(t, h.put(tt.path, properties), "Deploy")
			require.NotContains(t, methods(fake.Calls()), "Create", "UCP doesn't send the create again")
			h.requireCreateKept(tt.path)
			requireNotShown(t, h.delete(tt.path, testOwner), "Delete")
			require.Empty(t, writes(fake.Calls()), "UCP changes nothing in AWS")
			h.requireCreateKept(tt.path)

			c.at = c.at.Add(pastWindow)
			resp := h.delete(tt.path, testOwner)
			require.Equal(t, http.StatusNoContent, resp.status, resp.raw)
			require.Nil(t, h.record(tt.path))
		})
	}

	t.Run("a lost create that reads don't show yet", func(t *testing.T) {
		usePausingClock(t)
		h := newNativeHarness(t)
		h.fake.Opts.CreateVisibility = window
		late := readsLate{h.fake}
		registry, err := native.NewRegistry(schemas.Catalog{Native: map[string]string{nativeType: nativeSchemas[nativeType]}}, late)
		require.NoError(t, err)
		h.native = registry
		h.loseCreate(h.fake, nativePath, nativeProperties(1))

		requireNotShown(t, h.put(nativePath, nativeProperties(1)), "Deploy")
		require.NotContains(t, methods(h.fake.Calls()), "Create")
		h.requireCreateKept(nativePath)
	})

	t.Run("a resource deleted outside Radius right after its create", func(t *testing.T) {
		c := usePausingClock(t)
		h := newNativeHarness(t)
		h.fake.Opts.CreateVisibility = window
		h.deploy(nativePath, nativeProperties(1))
		h.cc.Remove(nativeType, "app-native")
		h.fake.Calls()

		requireNotShown(t, h.put(nativePath, nativeProperties(1)), "Deploy")
		require.NotContains(t, methods(h.fake.Calls()), "Create")
		requireNotShown(t, h.delete(nativePath, testOwner), "Delete")
		rec := h.record(nativePath)
		require.NotNil(t, rec, "UCP keeps the record")
		require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())

		c.at = c.at.Add(pastWindow)
		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusNoContent, resp.status, resp.raw)
		require.Nil(t, h.record(nativePath))
	})
}

// deleteLate is a handler whose delete call takes until after the window and then finds no resource.
type deleteLate struct {
	*nativefake.Handler
	clock *pausingClock
	after time.Duration
}

func (h deleteLate) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	h.clock.mu.Lock()
	h.clock.at = h.clock.at.Add(h.after)
	h.clock.mu.Unlock()
	return native.ErrNotFound
}

// Test_Native_NotShownYet_Straddle checks that a delete call sent inside the window, which AWS answers as not found
// after the window passed, still keeps the record, and that a request that ends while it waits for AWS to show a
// create keeps the record too.
func Test_Native_NotShownYet_Straddle(t *testing.T) {
	const window = time.Minute

	t.Run("delete call", func(t *testing.T) {
		c := usePausingClock(t)
		h := newNativeHarness(t)
		h.fake.Opts.CreateVisibility = window
		h.deploy(nativePath, nativeProperties(1))
		late := deleteLate{Handler: h.fake, clock: c, after: window + records.ClockSkew + time.Second}
		registry, err := native.NewRegistry(schemas.Catalog{Native: map[string]string{nativeType: nativeSchemas[nativeType]}}, late)
		require.NoError(t, err)
		h.native = registry

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "Delete again in 1 second.")
		require.NotNil(t, h.record(nativePath), "UCP keeps the record")
	})

	t.Run("the request ends while it waits", func(t *testing.T) {
		usePausingClock(t)
		records.Sleep = func(ctx context.Context, d time.Duration) error { return context.Canceled }
		h := newNativeHarness(t)
		h.fake.Opts.CreateVisibility = window
		h.failCreate(h.fake, nativePath, nativeProperties(1))

		resp := h.delete(nativePath, testOwner)
		require.NotEqual(t, http.StatusNoContent, resp.status, resp.raw)
		h.requireCreateKept(nativePath)
	})
}
