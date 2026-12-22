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

package kms

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

// Test_CreateGrantNotRetried checks, through the real SDK client, that the SDK never sends CreateGrant again after an
// error. Create reports KMS's ValidationError as a create AWS rejected, which drops the record, without checking
// awsapi.Retried, and that is right only because no earlier attempt can have made the grant. A ValidationError on the
// one attempt is still rejected.
func Test_CreateGrantNotRetried(t *testing.T) {
	createWith := func(t *testing.T, status int, body string) (int32, error) {
		var creates atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			switch r.Header.Get("X-Amz-Target") {
			case "TrentService.ListGrants":
				_, _ = w.Write([]byte(`{"Grants":[],"Truncated":false}`))
			case "TrentService.CreateGrant":
				if creates.Add(1) > 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"__type":"ValidationError","message":"1 validation error detected"}`))
					return
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			default:
				t.Errorf("unexpected call %s", r.Header.Get("X-Amz-Target"))
			}
		}))
		t.Cleanup(server.Close)
		cfg := aws.Config{
			Region:       region,
			Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			BaseEndpoint: aws.String(server.URL),
			APIOptions:   []func(*middleware.Stack) error{awsapi.RecordAttempts},
			Retryer: func() aws.Retryer {
				return retry.NewStandard(func(o *retry.StandardOptions) {
					o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
				})
			},
		}
		_, err := NewGrant(kms.NewFromConfig(cfg)).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: template, ClientToken: "token-1"})
		return creates.Load(), err
	}

	creates, err := createWith(t, http.StatusInternalServerError, `{"__type":"KMSInternalException","message":"internal error"}`)
	require.Equal(t, int32(1), creates, "the SDK sent the create again")
	var failure *native.Failure
	require.Error(t, err)
	require.False(t, errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected, "AWS may have made the grant: %v", err)

	creates, err = createWith(t, http.StatusBadRequest, `{"__type":"ValidationError","message":"1 validation error detected"}`)
	require.Equal(t, int32(1), creates)
	requireRejected(t, err, "1 validation error detected")
}
