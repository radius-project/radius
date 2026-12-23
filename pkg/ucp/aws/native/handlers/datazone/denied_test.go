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

package datazone

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// Test_DeniedDomain checks a call DataZone denies, decoded by the real DataZone client, as it answers every call about
// a domain deleted outside Radius: a delete fails with AWS's answer and says the domain may be gone, and it isn't
// taken as not found, because DataZone answers a missing permission the same way.
func Test_DeniedDomain(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Errortype", deniedCode)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"User is not permitted to perform operation"}`))
	}))
	t.Cleanup(server.Close)
	api := datazone.NewFromConfig(aws.Config{
		Region:       testRegion,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIATEST", "secret", ""),
		BaseEndpoint: aws.String(server.URL),
	})

	for name, err := range map[string]error{
		"asset type delete": NewAssetType(api).Delete(t.Context(), testRegion, testDomain+"|RadiusTestType"),
		"glossary delete":   NewGlossary(api).Delete(t.Context(), testRegion, testDomain+"|glossary1"),
	} {
		t.Run(name, func(t *testing.T) {
			require.NotErrorIs(t, err, native.ErrNotFound, "a missing permission looks the same")
			require.ErrorContains(t, err, "User is not permitted to perform operation")
			require.ErrorContains(t, err, "the domain may have been deleted outside Radius")
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.ClientError)
		})
	}
}
