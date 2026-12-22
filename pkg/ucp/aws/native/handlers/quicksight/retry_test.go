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

package quicksight

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/quicksight"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

// conflictAfterRetry is a Quick Sight endpoint that fails the first request with a 500, and answers every later one
// with ConflictException, as AWS would answer a call sent again while it still applies the first.
type conflictAfterRetry struct {
	mu       sync.Mutex
	requests int
}

func (s *conflictAfterRetry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	first := s.requests == 1
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if first {
		w.Header().Set("X-Amzn-Errortype", "InternalFailureException")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"Message": "internal error"}`))
		return
	}
	w.Header().Set("X-Amzn-Errortype", "ConflictException")
	w.WriteHeader(http.StatusConflict)
	_, _ = w.Write([]byte(`{"Message": "the resource is being updated"}`))
}

// newRetryClient returns the real Quick Sight client, with the SDK's standard retries and no backoff, and attempts
// recorded as handlers.All records them, sending to a new conflictAfterRetry.
func newRetryClient(t *testing.T) *quicksight.Client {
	server := httptest.NewServer(&conflictAfterRetry{})
	t.Cleanup(server.Close)
	return quicksight.NewFromConfig(aws.Config{
		Region:       region,
		Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		BaseEndpoint: aws.String(server.URL),
		APIOptions:   []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
				o.RateLimiter = ratelimit.None
			})
		},
	})
}

// Test_ConflictAfterRetry checks that a ConflictException the SDK got only after an earlier attempt that may have
// reached AWS is an unknown outcome, not a busy parent that applied nothing, and that a create keeps its identifier.
func Test_ConflictAfterRetry(t *testing.T) {
	requireUnknown := func(t *testing.T, err error) {
		t.Helper()
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.False(t, failure.Conflict, "%v", err)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, "%v", err)
	}

	id, err := NewFolderMembership(newRetryClient(t)).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: membershipTemplate()})
	requireUnknown(t, err)
	require.Equal(t, account+"|sales|DASHBOARD|dash-1", id)

	requireUnknown(t, NewFolderMembership(newRetryClient(t)).Delete(t.Context(), native.RegionScope(region), account+"|sales|DASHBOARD|dash-1"))

	id, err = NewTemplateAlias(newRetryClient(t)).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: aliasTemplate()})
	requireUnknown(t, err)
	require.Equal(t, account+"|report|live", id)

	requireUnknown(t, NewTemplateAlias(newRetryClient(t)).Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(region), Identifier: account + "|report|live", Desired: with(aliasTemplate(), map[string]any{"TemplateVersionNumber": float64(3)}),
		Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/TemplateVersionNumber", Value: float64(3)}},
	}))
}

// Test_TemplateAlias_ExistsAfterRetry checks, through the real SDK client, a create the SDK sent again after a 5xx and
// AWS answered with ResourceExistsException, when pointing the alias to the template's version then fails, such as
// because the credentials can create aliases but not update them. The first attempt may have made the alias, so the
// outcome is unknown and the create keeps the identifier. When AWS answers the first attempt with
// ResourceExistsException, the alias was there before the create, so the update's rejection stands.
func Test_TemplateAlias_ExistsAfterRetry(t *testing.T) {
	createWith := func(t *testing.T, failFirst bool) (string, int, error) {
		var creates atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodPost:
				if creates.Add(1) == 1 && failFirst {
					w.Header().Set("X-Amzn-Errortype", "InternalFailureException")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"Message": "internal error"}`))
					return
				}
				w.Header().Set("X-Amzn-Errortype", "ResourceExistsException")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"Message": "the template already has the alias"}`))
			case http.MethodPut:
				w.Header().Set("X-Amzn-Errortype", "AccessDeniedException")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"Message": "not authorized to update the alias"}`))
			default:
				t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			}
		}))
		t.Cleanup(server.Close)
		client := quicksight.NewFromConfig(aws.Config{
			Region:       region,
			Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			BaseEndpoint: aws.String(server.URL),
			APIOptions:   []func(*middleware.Stack) error{awsapi.RecordAttempts},
			Retryer: func() aws.Retryer {
				return retry.NewStandard(func(o *retry.StandardOptions) {
					o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
					o.RateLimiter = ratelimit.None
				})
			},
		})
		id, err := NewTemplateAlias(client).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: aliasTemplate()})
		return id, int(creates.Load()), err
	}

	id, creates, err := createWith(t, true)
	require.Equal(t, 2, creates, "the first attempt and the retry")
	require.Equal(t, account+"|report|live", id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.False(t, failure.ClientError, "%v", err)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "%v", err)
	require.Contains(t, failure.Message, "AccessDeniedException")

	_, creates, err = createWith(t, false)
	require.Equal(t, 1, creates)
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError, "%v", err)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, "%v", err)
}
