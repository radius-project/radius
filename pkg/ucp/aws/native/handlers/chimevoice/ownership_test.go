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

package chimevoice

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/chimesdkvoice"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_Deploy_LostPutThenRollback adds cy in a Put whose response is lost after AWS applied it, and deploys the last
// template again at once, while a list still misses cy. The alias owns cy, which the failed update may have added, so
// the rollback deletes it, even though the read before the rollback didn't show it.
func Test_Deploy_LostPutThenRollback(t *testing.T) {
	var api *fakeAPI
	s := credentialsSuite(t, func(store *awsfake.CloudControl) native.Handler {
		h := newTracked(store)
		api = h.api
		return h
	})
	d := nativetest.NewDeployment(t, s)
	last := creds(testVC, "ana", "secret-ana", "bo", "secret-bo")
	d.Deploy(last)

	api.failer.FailOn(0, apiError(http.StatusInternalServerError, "ServiceFailureException", "failed"), true)
	status, _ := d.Put(creds(testVC, "ana", "secret-ana", "bo", "secret-bo", "cy", "secret-cy"))
	require.Equal(t, http.StatusInternalServerError, status, "AWS may have applied the Put")
	require.Equal(t, []string{"ana", "bo", "cy"}, api.usernames(testVC), "the Put applied")

	d.Deploy(last)
	require.Equal(t, []string{"ana", "bo"}, api.usernames(testVC), "the rollback deletes cy, which a list didn't show yet")
}

// Test_Deploy_LostReplaceAllThenRollback replaces ana, the only username, with cy. AWS confirms ana's delete, then
// applies the Put of cy but its response is lost, and the last template is deployed again at once, while a list still
// misses cy. The Voice Connector then lists no username the alias may own, but it still exists, so the rollback stays
// an update: it deletes cy, which the alias owns, and puts ana back.
func Test_Deploy_LostReplaceAllThenRollback(t *testing.T) {
	var api *fakeAPI
	s := credentialsSuite(t, func(store *awsfake.CloudControl) native.Handler {
		h := newTracked(store)
		api = h.api
		return h
	})
	d := nativetest.NewDeployment(t, s)
	last := creds(testVC, "ana", "secret-ana")
	d.Deploy(last)

	api.failer.FailOn(1, apiError(http.StatusInternalServerError, "ServiceFailureException", "failed"), true)
	status, _ := d.Put(creds(testVC, "cy", "secret-cy"))
	require.Equal(t, http.StatusInternalServerError, status, "AWS may have applied the Put")
	require.Equal(t, []string{"cy"}, api.usernames(testVC), "AWS deleted ana and applied the Put")

	d.Deploy(last)
	require.Equal(t, []string{"ana"}, api.usernames(testVC), "the rollback deletes cy, which a list didn't show yet")
}

// Test_Update_ThrottledPutThroughSDK sends, through the real Amazon Chime SDK Voice client, a Put that adds cy, which
// AWS throttles on every attempt the SDK makes, as the SDK's retries allow. A throttle comes before AWS acts on a call, so the Put applied nothing:
// the update is throttled, which UCP answers with 429, and the alias doesn't own cy. When the first attempt failed with
// a 5xx instead, that attempt may have applied the Put, so the alias owns cy, and the update is still throttled.
func Test_Update_ThrottledPutThroughSDK(t *testing.T) {
	for _, tt := range []struct {
		name      string
		firstFail bool
		outcome   native.Outcome
		owned     []string
	}{
		{"AWS throttles every attempt", false, native.OutcomeRejected, []string{"ana", "bo"}},
		{"AWS fails the first attempt, then throttles", true, native.OutcomeUnknown, []string{"ana", "bo", "cy"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var puts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !strings.HasSuffix(r.URL.Path, "/termination/credentials") || r.URL.Query().Get("operation") != "put" {
					t.Errorf("unexpected call %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if puts.Add(1) == 1 && tt.firstFail {
					w.Header().Set("X-Amzn-Errortype", "ServiceFailureException")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"Message":"failed"}`))
					return
				}
				w.Header().Set("X-Amzn-Errortype", "ThrottledClientException")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"Message":"slow down"}`))
			}))
			t.Cleanup(server.Close)
			h := NewTerminationCredentials(chimesdkvoice.NewFromConfig(aws.Config{
				Region:       region,
				Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
				BaseEndpoint: aws.String(server.URL),
				APIOptions:   []func(*middleware.Stack) error{awsapi.RecordAttempts},
				Retryer: func() aws.Retryer {
					return retry.NewStandard(func(o *retry.StandardOptions) {
						o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
					})
				},
			}))
			h.wait = noWait

			identifier := testVC + "|x"
			request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "ana", "secret-ana", "bo", "secret-bo", "cy", "secret-cy"), "ana", "bo", "cy")
			request.Owned = []map[string]any{read("", testVC, "ana", "bo")}
			err := h.Update(t.Context(), request)
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			if tt.firstFail {
				require.Equal(t, int32(2), puts.Load(), "the SDK retried the Put after the 5xx")
			}
			require.True(t, failure.Throttled, "%v", err)
			require.False(t, failure.ClientError, "%v", err)
			require.Equal(t, tt.outcome, failure.Outcome, "%v", err)
			owned := []string{}
			for _, set := range failure.Owned {
				owned = append(owned, usernamesOf(set)...)
			}
			slices.Sort(owned)
			require.Equal(t, tt.owned, slices.Compact(owned))
		})
	}
}
