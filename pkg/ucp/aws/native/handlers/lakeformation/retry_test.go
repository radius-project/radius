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

package lakeformation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_DataLakeSettings_PutRejectedAfterRetry checks, through the real SDK client, an APPEND update that removes the
// managed admin adminB and adds reader in one Put. When the SDK got AWS's rejection only on a retry after a 5xx, the
// first attempt may have applied the Put, so the outcome is unknown: the alias still owns adminB, whose removal isn't
// confirmed, and may own reader, but never outside, which AWS had before. A rejection of the first attempt applied
// nothing.
func Test_DataLakeSettings_PutRejectedAfterRetry(t *testing.T) {
	updateWith := func(t *testing.T, failFirst bool) (int32, error) {
		var puts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/GetDataLakeSettings":
				_, _ = w.Write([]byte(`{"DataLakeSettings":{"DataLakeAdmins":[{"DataLakePrincipalIdentifier":"` + outside + `"},{"DataLakePrincipalIdentifier":"` + adminA + `"},{"DataLakePrincipalIdentifier":"` + adminB + `"}]}}`))
			case "/PutDataLakeSettings":
				if puts.Add(1) == 1 && failFirst {
					w.Header().Set("X-Amzn-Errortype", "InternalServiceException")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"Message":"internal error"}`))
					return
				}
				w.Header().Set("X-Amzn-Errortype", "AccessDeniedException")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"Message":"not authorized"}`))
			default:
				t.Errorf("unexpected call %s", r.URL.Path)
			}
		}))
		t.Cleanup(server.Close)
		h := NewDataLakeSettings(lakeformation.NewFromConfig(aws.Config{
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
		last := map[string]any{"MutationType": mutationAppend, "Admins": admins(adminA, adminB)}
		request := updateRequest(t, last, map[string]any{"MutationType": mutationAppend, "Admins": admins(adminA, outside, reader)})
		request.Owned = []map[string]any{last}
		err := h.Update(t.Context(), request)
		return puts.Load(), err
	}

	puts, err := updateWith(t, true)
	require.Equal(t, int32(2), puts, "the first attempt and the retry")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "%v", err)
	require.False(t, failure.ClientError, "%v", err)
	require.Equal(t, []string{adminA, adminB, reader}, ownedAdminIDs(failure.Owned), "the Put could add only reader, which AWS didn't have")

	puts, err = updateWith(t, false)
	require.Equal(t, int32(1), puts)
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, "%v", err)
	require.True(t, failure.ClientError, "%v", err)
}

// settingsServer is a Lake Formation endpoint for the real SDK client that keeps the settings in the fake. Once armed,
// it fails the next PutDataLakeSettings with a 500, after applying it when apply is set, as when AWS applied a Put
// whose response was lost, and denies every retry of it.
type settingsServer struct {
	api   *fakeAPI
	armed atomic.Bool
	apply bool
	puts  atomic.Int32
}

func (s *settingsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/GetDataLakeSettings":
		out, err := s.api.GetDataLakeSettings(r.Context(), &lakeformation.GetDataLakeSettingsInput{})
		if err != nil {
			w.Header().Set("X-Amzn-Errortype", "EntityNotFoundException")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"Message":"` + err.Error() + `"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"DataLakeSettings": out.DataLakeSettings})
	case "/PutDataLakeSettings":
		in := &lakeformation.PutDataLakeSettingsInput{}
		if err := json.NewDecoder(r.Body).Decode(in); err != nil {
			w.Header().Set("X-Amzn-Errortype", "InvalidInputException")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !s.armed.Load() {
			if _, err := s.api.PutDataLakeSettings(r.Context(), in); err != nil {
				w.Header().Set("X-Amzn-Errortype", "InvalidInputException")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if s.puts.Add(1) == 1 {
			if s.apply {
				_, _ = s.api.PutDataLakeSettings(r.Context(), in)
			}
			w.Header().Set("X-Amzn-Errortype", "InternalServiceException")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"Message":"internal error"}`))
			return
		}
		w.Header().Set("X-Amzn-Errortype", "AccessDeniedException")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"Message":"not authorized"}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// deployThroughSDK returns a deployment of APPEND data lake settings through UCP's controllers and worker, whose
// handler calls a settingsServer with the real SDK client, retrying as handlers.All's clients do. AWS starts with
// outside, an admin added outside Radius.
func deployThroughSDK(t *testing.T, apply bool) (*nativetest.Deployment, *settingsServer) {
	server := &settingsServer{apply: apply}
	s := settingsSuite(t, mutationAppend)
	s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		store.Put(settingsType, settingsIdentifier, map[string]any{"Admins": admins(outside)})
		server.api = newFakeAPI(store)
		endpoint := httptest.NewServer(server)
		t.Cleanup(endpoint.Close)
		return NewDataLakeSettings(lakeformation.NewFromConfig(aws.Config{
			Region:       region,
			Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			BaseEndpoint: aws.String(endpoint.URL),
			APIOptions:   []func(*middleware.Stack) error{awsapi.RecordAttempts},
			Retryer: func() aws.Retryer {
				return retry.NewStandard(func(o *retry.StandardOptions) {
					o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
				})
			},
		}))
	}
	return nativetest.NewDeployment(t, s), server
}

// failPut deploys properties with the server's next Put failing as settingsServer says, and requires UCP to answer
// 500, because AWS may have applied the Put.
func failPut(t *testing.T, d *nativetest.Deployment, server *settingsServer, properties map[string]any) {
	t.Helper()
	server.armed.Store(true)
	status, _ := d.Put(properties)
	server.armed.Store(false)
	require.Equal(t, int32(2), server.puts.Load(), "the first attempt and the retry")
	require.Equal(t, http.StatusInternalServerError, status, "AWS may have applied the Put")
}

// Test_Deploy_AppendLostThenRejected checks an APPEND deploy that replaces the managed admin adminB with reader in a Put
// AWS applied before its response was lost, and whose retry AWS denied. The alias owns reader, which the Put may have
// added, so a deploy that goes back to the last template removes reader, and keeps the admin added outside Radius.
func Test_Deploy_AppendLostThenRejected(t *testing.T) {
	d, server := deployThroughSDK(t, true)
	last := map[string]any{"MutationType": mutationAppend, "Admins": admins(adminA, adminB)}
	d.Deploy(last)
	require.Equal(t, []string{outside, adminA, adminB}, sdkPrincipalIDs(awsSettings(t, server.api).DataLakeAdmins))

	failPut(t, d, server, map[string]any{"MutationType": mutationAppend, "Admins": admins(adminA, reader)})
	require.Equal(t, []string{outside, adminA, reader}, sdkPrincipalIDs(awsSettings(t, server.api).DataLakeAdmins), "the first attempt applied the Put")

	d.Deploy(last)
	require.Equal(t, []string{outside, adminA, adminB}, sdkPrincipalIDs(awsSettings(t, server.api).DataLakeAdmins),
		"the deploy removes reader, which Radius added, and keeps the admin added outside Radius")
}

// Test_Deploy_AppendOutsideAdminInFailedUpdate checks an APPEND update whose template also lists outside, an admin
// someone added outside Radius before it, and whose Put fails with an unknown outcome, whether or not AWS applied it.
// The Put could add only reader, so a deploy that goes back to the last template removes reader and keeps outside.
func Test_Deploy_AppendOutsideAdminInFailedUpdate(t *testing.T) {
	for name, apply := range map[string]bool{"applied": true, "not applied": false} {
		t.Run(name, func(t *testing.T) {
			d, server := deployThroughSDK(t, apply)
			last := map[string]any{"MutationType": mutationAppend, "Admins": admins(adminA, adminB)}
			d.Deploy(last)

			failPut(t, d, server, map[string]any{"MutationType": mutationAppend, "Admins": admins(adminA, outside, reader)})

			d.Deploy(last)
			require.ElementsMatch(t, []string{outside, adminA, adminB}, sdkPrincipalIDs(awsSettings(t, server.api).DataLakeAdmins),
				"the deploy keeps outside, which was there before the failed update")
		})
	}
}
