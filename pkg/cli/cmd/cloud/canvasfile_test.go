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
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

func Test_Label(t *testing.T) {
	for name, want := range map[string]string{
		"secret_key":        "Secret key",
		"serviceAccountKey": "Service account key",
		"apiKeyAndQueues":   "API key and queues",
		"key_id":            "Key ID",
		"token":             "Token",
	} {
		require.Equal(t, want, label(name), name)
	}
}

var testPlugin = &folder.Plugin{
	Name: "widgets", DisplayName: "Widgets", Namespace: "Widgets", Scope: []string{"projects", "regions"}, ConsoleURL: "https://console.widgets.example.com",
	Credentials: []auth.Credential{{
		Kind: "apiKey", Description: "An API key.", Auth: "apiKey", Fields: []string{"access_key", "secret_key"},
		APIKey: &auth.APIKey{Header: "X-Auth-Token", Field: "secret_key"}, Send: []string{"access_key", "secret_key"}, NotSecret: []string{"access_key"},
	}},
	Types: []*rest.Schema{{Schema: cloudresource.Schema{TypeName: "Widgets.Widgets/Widget"}}, {Schema: cloudresource.Schema{TypeName: "Widgets.Widgets/Gadget"}}},
}

const testImage = "localhost:5000/plugin-widgets@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func Test_WriteCloudFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clouds", "widgets.yaml")
	pack := recipePack{Repository: "https://github.com/contoso/recipes", Path: "recipe-packs/widgets.bicep", Commit: "0123456789abcdef0123456789abcdef01234567"}
	require.NoError(t, writeCloudFile(path, testPlugin, testImage, "br:localhost:5000/plugin-widgets/bicep:dev", "localhost:5000/plugin-widgets:dev", pack))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, `# Written by rad cloud publish localhost:5000/plugin-widgets:dev. Run it again to update this file. It never holds a credential.
name: widgets
displayName: Widgets
namespace: Widgets
scope:
  - projects
  - regions
consoleURL: https://console.widgets.example.com
image: `+testImage+`
types:
  - Widgets.Widgets/Gadget
  - Widgets.Widgets/Widget
credentials:
  - kind: apiKey
    description: An API key.
    fields:
      - access_key
      - secret_key
    auth: apiKey
    apiKey:
      header: X-Auth-Token
      field: secret_key
    send:
      - access_key
      - secret_key
    notSecret:
      - access_key
    label: API key
    labels:
      access_key: Access key
      secret_key: Secret key
    secret:
      - secret_key
recipePack:
  repository: https://github.com/contoso/recipes
  path: recipe-packs/widgets.bicep
  commit: 0123456789abcdef0123456789abcdef01234567
bicepExtension: br:localhost:5000/plugin-widgets/bicep:dev
`, string(data))

	// Without a recipe pack, the file says to fill it in.
	require.NoError(t, writeCloudFile(path, testPlugin, testImage, "", "x", recipePack{}))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "# Fill in recipePack")
	require.Contains(t, string(data), "recipePack:\n  repository: \"\"\n")

	// A link could send the write somewhere else.
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "elsewhere.yaml"), path))
	require.ErrorContains(t, writeCloudFile(path, testPlugin, testImage, "", "x", pack), "isn't a regular file")
}

func Test_ParseRecipePack(t *testing.T) {
	commit := "0123456789abcdef0123456789abcdef01234567"
	got, err := parseRecipePack("https://github.com/contoso/recipes//recipe-packs/widgets/widgets.bicep@" + commit)
	require.NoError(t, err)
	require.Equal(t, recipePack{Repository: "https://github.com/contoso/recipes", Path: "recipe-packs/widgets/widgets.bicep", Commit: commit}, got)
	for _, wrong := range []string{
		"https://github.com/contoso/recipes//widgets.bicep@main",
		"https://github.com/contoso/recipes/widgets.bicep@" + commit,
		"github.com/contoso/recipes//widgets.bicep@" + commit,
	} {
		_, err := parseRecipePack(wrong)
		require.ErrorContains(t, err, "--recipe-pack takes", wrong)
	}
}
