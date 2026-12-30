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


package plugintest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/folder"
)

func Test_LiveHeader(t *testing.T) {
	apiKey := auth.Credential{Kind: "secretKey", Auth: "apiKey", APIKey: &auth.APIKey{Header: "X-Auth-Token", Field: "secretKey"}}
	jwt := auth.Credential{Kind: "serviceAccountKey", Auth: "jwtBearer"}
	tests := []struct {
		name        string
		credentials []auth.Credential
		want        string
	}{
		{"none", nil, auth.HeaderBearer},
		{"apiKey only", []auth.Credential{apiKey}, "X-Auth-Token"},
		{"mixed", []auth.Credential{apiKey, jwt}, auth.HeaderBearer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &folder.Folder{Cloud: &folder.Cloud{Credentials: tt.credentials}}
			require.Equal(t, tt.want, liveHeader(f))
		})
	}
}
