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


package cloud

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/plugintest"
)

func Test_TestRunner_ReadCredential(t *testing.T) {
	dir := t.TempDir()
	for name, value := range map[string]string{"access": "AKID\n", "secret": "s3cret"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600))
	}
	f := &folder.Folder{Cloud: &folder.Cloud{Credentials: []auth.Credential{{Kind: "accessKey", Auth: "apiKey", Fields: []string{"access_key", "secret_key"}}}}}
	tests := []struct {
		name  string
		kind  string
		files []string
		err   string
	}{
		{"both fields", "AccessKey", []string{"access_key=" + filepath.Join(dir, "access"), "secret_key=" + filepath.Join(dir, "secret")}, ""},
		{"a field is missing", "accessKey", []string{"access_key=" + filepath.Join(dir, "access")}, "needs --credential-file for secret_key"},
		{"unknown kind", "token", nil, `"token" is not one of cloud.yaml's: accessKey`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &TestRunner{folder: f, CredentialKind: tt.kind, CredentialFiles: tt.files}
			err := r.readCredential()
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, &plugintest.LiveCredential{Kind: "accessKey", Data: map[string]string{"access_key": "AKID", "secret_key": "s3cret"}}, r.credential)
		})
	}
}
