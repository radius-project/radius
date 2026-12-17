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

package clientv2

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/stretchr/testify/require"
)

const (
	baseURI            = "https://127.0.0.1:49176/apis/api.ucp.dev/v1alpha3"
	resourceID         = "/planes/radius/local/resourceGroups/kind-radius-wi/providers/Microsoft.Resources/deployments/rad-deploy-test"
	operationsEndpoint = "/operations"
)

func TestTryUnfoldResponseError(t *testing.T) {
	tests := []struct {
		name string
		body string
		want *v1.ErrorDetails
	}{
		{
			name: "kubernetes-status",
			body: `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"access to the Radius API is forbidden","reason":"Forbidden","code":403}`,
		},
		{
			name: "missing-error",
			body: `{}`,
		},
		{
			name: "null-error",
			body: `{"error":null}`,
		},
		{
			name: "empty-error",
			body: `{"error":{}}`,
		},
		{
			name: "empty-code-and-message",
			body: `{"error":{"code":"","message":""}}`,
		},
		{
			name: "invalid-json",
			body: `not JSON`,
		},
		{
			name: "empty-body",
		},
		{
			name: "arm-error",
			body: `{"error":{"code":"Forbidden","message":"access denied","details":[{"code":"AuthorizationFailed","message":"missing permission"}]}}`,
			want: &v1.ErrorDetails{
				Code:    "Forbidden",
				Message: "access denied",
				Details: []*v1.ErrorDetails{{Code: "AuthorizationFailed", Message: "missing permission"}},
			},
		},
		{
			name: "code-only",
			body: `{"error":{"code":"Forbidden"}}`,
			want: &v1.ErrorDetails{Code: "Forbidden"},
		},
		{
			name: "message-only",
			body: `{"error":{"message":"access denied"}}`,
			want: &v1.ErrorDetails{Message: "access denied"},
		},
		{
			name: "details-only",
			body: `{"error":{"details":[{"code":"InvalidTemplate","message":"template is invalid"}]}}`,
			want: &v1.ErrorDetails{Details: []*v1.ErrorDetails{{Code: "InvalidTemplate", Message: "template is invalid"}}},
		},
		{
			name: "target-only",
			body: `{"error":{"target":"properties.recipe"}}`,
			want: &v1.ErrorDetails{Target: "properties.recipe"},
		},
		{
			name: "additional-info-only",
			body: `{"error":{"additionalInfo":[{"type":"PolicyViolation","info":{"policy":"deny"}}]}}`,
			want: &v1.ErrorDetails{AdditionalInfo: []*v1.ErrorAdditionalInfo{{Type: "PolicyViolation", Info: map[string]any{"policy": "deny"}}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				Status:     "403 Forbidden",
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
				Request: &http.Request{
					Method: http.MethodGet,
					URL:    parseURL(t, baseURI+resourceID+operationsEndpoint+"?api-version="+apiVersion),
				},
			}
			respErr := runtime.NewResponseError(resp)
			require.Equal(t, tt.want, TryUnfoldResponseError(respErr))
			require.Equal(t, tt.want, TryUnfoldResponseError(respErr), "repeated decoding must return the same details")
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tt.body, string(body), "decoding must preserve the response body")
		})
	}
}

func TestUnfoldResponseError(t *testing.T) {
	type args struct {
		resp *http.Response
	}
	tests := []struct {
		name string
		args args
		code string
	}{
		{
			name: "deployment-failed",
			args: args{
				resp: &http.Response{
					Status:     "200 OK",
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{ "id": null, "error": { "code": "DeploymentFailed", "target": null, "message": "At least one resource deployment operation failed." } }`)),
					Request: &http.Request{
						Method: http.MethodGet,
						URL:    parseURL(t, baseURI+resourceID+operationsEndpoint+"?api-version="+apiVersion),
					},
				},
			},
			code: "DeploymentFailed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			respErr := runtime.NewResponseError(tt.args.resp)
			errorDetails := TryUnfoldResponseError(respErr)
			require.Equal(t, tt.code, errorDetails.Code)
		})
	}
}

// TestTryUnfoldResponseError_Idempotent verifies that calling TryUnfoldResponseError
// multiple times on the same error returns the same details each time. Previously the
// first call consumed the response body, so a second call returned nil and any caller
// dereferencing the result (e.g. recipes.GetErrorDetails(err).Code) panicked.
func TestTryUnfoldResponseError_Idempotent(t *testing.T) {
	resp := &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{ "id": null, "error": { "code": "DeploymentFailed", "target": null, "message": "At least one resource deployment operation failed." } }`)),
		Request: &http.Request{
			Method: http.MethodGet,
			URL:    parseURL(t, baseURI+resourceID+operationsEndpoint+"?api-version="+apiVersion),
		},
	}
	respErr := runtime.NewResponseError(resp)

	first := TryUnfoldResponseError(respErr)
	require.NotNil(t, first)
	require.Equal(t, "DeploymentFailed", first.Code)

	second := TryUnfoldResponseError(respErr)
	require.NotNil(t, second, "repeated call must not return nil after the body was read once")
	require.Equal(t, first.Code, second.Code)
}

func Test_readResponseBody(t *testing.T) {
	type args struct {
		resp *http.Response
	}
	tests := []struct {
		name    string
		args    args
		want    []byte
		wantErr bool
	}{
		{
			name: "nil-body",
			args: args{
				resp: &http.Response{
					Status:     "200 OK",
					StatusCode: http.StatusOK,
					Body:       nil,
					Request: &http.Request{
						Method: http.MethodGet,
						URL:    parseURL(t, baseURI+resourceID+operationsEndpoint+"?api-version="+apiVersion),
					},
				},
			},
			want:    []byte{},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readResponseBody(tt.args.resp)
			if (err != nil) != tt.wantErr {
				t.Errorf("readResponseBody() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("readResponseBody() = %v, want %v", got, tt.want)
			}
		})
	}
}
