/*
Copyright 2026 The Radius Authors.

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

package credentialconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	testWIFConfig = `{"type":"external_account","audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/k","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","token_url":"https://sts.googleapis.com/v1/token","credential_source":{"file":"/var/run/secrets/gcp/token"}}`
	testKey       = `{"type":"service_account","client_email":"sa@p.iam.gserviceaccount.com","private_key":"fake-private-key"}`
)

func Test_ValidateWorkloadIdentityFederationConfig(t *testing.T) {
	tests := []struct {
		name string
		data string
		err  string
	}{
		{name: "valid", data: testWIFConfig},
		{name: "empty", data: "", err: "empty"},
		{name: "not json", data: "{", err: "not valid JSON"},
		{name: "service account key", data: testKey, err: "use the ServiceAccountKey credential kind"},
		{name: "wrong type", data: `{"type":"authorized_user"}`, err: `got "authorized_user"`},
		{name: "private key", data: `{"type":"external_account","private_key":"x"}`, err: "must not contain a private key"},
		{name: "no audience", data: `{"type":"external_account","subject_token_type":"t","token_url":"u","credential_source":{"file":"f"}}`, err: "audience"},
		{name: "no file source", data: `{"type":"external_account","audience":"a","subject_token_type":"t","token_url":"u","credential_source":{"url":"http://x"}}`, err: "credential_source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateWorkloadIdentityFederationConfig([]byte(tt.data))
			if tt.err == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.err)
		})
	}
}

func Test_ValidateServiceAccountKey(t *testing.T) {
	tests := []struct {
		name string
		data string
		err  string
	}{
		{name: "valid", data: testKey},
		{name: "wif config", data: testWIFConfig, err: "use the WorkloadIdentityFederation credential kind"},
		{name: "wrong type", data: `{"type":"authorized_user"}`, err: `got "authorized_user"`},
		{name: "no private key", data: `{"type":"service_account","client_email":"e"}`, err: "private_key"},
		{name: "no client email", data: `{"type":"service_account","private_key":"k"}`, err: "client_email"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateServiceAccountKey([]byte(tt.data))
			if tt.err == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.err)
		})
	}
}
