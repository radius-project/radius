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

package ec2

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// Test_ReadBeforeChange_Denied checks a read that EC2 denies before a change, decoded by the real EC2 client. EC2
// answers UnauthorizedOperation with 403, a code the SDK doesn't model, so its fault is unknown, and the read must
// still count as a client error that changed nothing, so UCP answers 400 rather than 500.
func Test_ReadBeforeChange_Denied(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>UnauthorizedOperation</Code>` +
			`<Message>You are not authorized to perform this operation.</Message></Error></Errors><RequestID>r</RequestID></Response>`))
	}))
	t.Cleanup(server.Close)
	api := awsec2.NewFromConfig(aws.Config{
		Region:       testRegion,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIATEST", "secret", ""),
		BaseEndpoint: aws.String(server.URL),
	})

	requireDenied := func(t *testing.T, err error) {
		t.Helper()
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError, "a denied read is the request's fault")
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.Contains(t, failure.Message, "UnauthorizedOperation")
	}

	t.Run("main route table create", func(t *testing.T) {
		h := NewMainRouteTableAssociation(api)
		h.wait = noPause
		id, err := h.Create(t.Context(), createRequest(mainProps(mainTestTable)))
		require.Empty(t, id)
		requireDenied(t, err)
	})
	t.Run("secondary subnet delete", func(t *testing.T) {
		requireDenied(t, NewSecondarySubnet(api).Delete(t.Context(), testRegion, "ss-0123456789abcdef0"))
	})
}
