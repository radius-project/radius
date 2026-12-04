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

	id, err := NewFolderMembership(newRetryClient(t)).Create(t.Context(), native.CreateRequest{Region: region, Properties: membershipTemplate()})
	requireUnknown(t, err)
	require.Equal(t, account+"|sales|DASHBOARD|dash-1", id)

	requireUnknown(t, NewFolderMembership(newRetryClient(t)).Delete(t.Context(), region, account+"|sales|DASHBOARD|dash-1"))

	id, err = NewTemplateAlias(newRetryClient(t)).Create(t.Context(), native.CreateRequest{Region: region, Properties: aliasTemplate()})
	requireUnknown(t, err)
	require.Equal(t, account+"|report|live", id)

	requireUnknown(t, NewTemplateAlias(newRetryClient(t)).Update(t.Context(), native.UpdateRequest{
		Region: region, Identifier: account + "|report|live", Desired: with(aliasTemplate(), map[string]any{"TemplateVersionNumber": float64(3)}),
		Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/TemplateVersionNumber", Value: float64(3)}},
	}))
}
