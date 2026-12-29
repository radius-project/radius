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

package sdk

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/stretchr/testify/require"
)

func Test_reportErrorFromResponse(t *testing.T) {
	t.Run("empty body", func(t *testing.T) {
		response := &http.Response{
			StatusCode: http.StatusBadGateway,
			Header: http.Header{
				"Content-Type":   []string{"application/json"},
				"Another-Header": []string{"some", "value"},
			},
			Body: nil,
		}

		expected := `An unknown error was returned while testing Radius API status:
Status Code: 502
Response Headers:
  Another-Header: some
  Another-Header: value
  Content-Type: application/json
Response Body: (empty)
`
		actual := reportErrorFromResponse(response)
		require.EqualError(t, actual, expected)
	})

	t.Run("with body", func(t *testing.T) {
		response := &http.Response{
			StatusCode: http.StatusBadGateway,
			Header: http.Header{
				"Content-Type":   []string{"application/json"},
				"Another-Header": []string{"some", "value"},
			},
			Body: io.NopCloser(bytes.NewBufferString(`{"message": "some error"}`)),
		}

		expected := `An unknown error was returned while testing Radius API status:
Status Code: 502
Response Headers:
  Another-Header: some
  Another-Header: value
  Content-Type: application/json
Response Body:
{"message": "some error"}
`
		actual := reportErrorFromResponse(response)
		require.EqualError(t, actual, expected)
	})

	// The error unwraps to the response's *azcore.ResponseError, so rad can
	// match its status and ARM error code.
	// An ARM error is described by its code and message instead.
	for _, tt := range []struct {
		name        string
		body        io.ReadCloser
		wantCode    string
		wantMessage string
	}{
		{name: "no body"},
		{name: "no ARM code", body: io.NopCloser(bytes.NewBufferString(`{"kind":"Status","code":503}`))},
		{
			name:        "ARM code without message",
			body:        io.NopCloser(bytes.NewBufferString(`{"error":{"code":"AuthorizationUnavailable"}}`)),
			wantCode:    "AuthorizationUnavailable",
			wantMessage: "The Radius API status check failed with status code 503 and error code AuthorizationUnavailable",
		},
		{
			name:        "ARM code and message",
			body:        io.NopCloser(bytes.NewBufferString(`{"error":{"code":"AuthorizationUnavailable","message":"not ready"}}`)),
			wantCode:    "AuthorizationUnavailable",
			wantMessage: "The Radius API status check failed with status code 503 and error code AuthorizationUnavailable: not ready",
		},
	} {
		t.Run("unwraps response error: "+tt.name, func(t *testing.T) {
			actual := reportErrorFromResponse(&http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: tt.body})
			responseErr, ok := errors.AsType[*azcore.ResponseError](actual)
			require.True(t, ok)
			require.Equal(t, http.StatusServiceUnavailable, responseErr.StatusCode)
			require.Equal(t, tt.wantCode, responseErr.ErrorCode)
			if tt.wantMessage != "" {
				require.EqualError(t, actual, tt.wantMessage)
			} else {
				require.True(t, strings.HasPrefix(actual.Error(), "An unknown error was returned while testing Radius API status:\n"))
			}
		})
	}
}
