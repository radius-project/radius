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

package folder

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

func Test_SecretSuspects(t *testing.T) {
	s := &rest.Schema{Schema: cloudresource.Schema{
		Properties: map[string]any{
			"name":                  map[string]any{"type": "string"},
			"environment_variables": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
			"secret_environment_variables": map[string]any{"type": "object", "description": "Secret environment variables of the container.",
				"properties": map[string]any{"<secret_environment_variableKey>": map[string]any{"type": "string"}}, "additionalProperties": true},
			"registry_password": map[string]any{"type": "string", "format": "password"},
			"secretName":        map[string]any{"type": "string", "description": "The name of the secret in Secret Manager."},
			"passwordPolicy":    map[string]any{"type": "object", "description": "Password policy settings."},
			"auth": map[string]any{"type": "object", "properties": map[string]any{
				"clientSecret": map[string]any{"type": "string"},
				"pin":          map[string]any{"type": "string", "description": "The password of the device. Six digits."},
			}},
			"token_checksum":                 map[string]any{"type": "string", "description": "A checksum of the secret.", "readOnly": true},
			"labels":                         map[string]any{"type": "object", "description": "The labels assigned to this Secret."},
			"passwordPolicyEnforcementState": map[string]any{"type": "string", "description": "Which password policy applies."},
			"secretVersionForApiKey":         map[string]any{"type": "string", "description": "The Secret Manager version of the API key."},
			"secret":                         map[string]any{"type": "object", "description": "A note describing a secret."},
			"usernamePassword": map[string]any{"type": "object", "properties": map[string]any{
				"username": map[string]any{"type": "string"},
				"password": map[string]any{"type": "string"},
			}},
			"api_key": map[string]any{"type": "string"},
		},
		WriteOnlyProperties: []string{"/properties/api_key"},
		ReadOnlyProperties:  []string{"/properties/token_checksum"},
	}, NotSecretProperties: []string{"/properties/secret"}}
	require.Equal(t, []string{
		"/properties/auth/clientSecret",
		"/properties/auth/pin",
		"/properties/registry_password",
		"/properties/secret_environment_variables",
		"/properties/usernamePassword/password",
	}, SecretSuspects(s))
}
