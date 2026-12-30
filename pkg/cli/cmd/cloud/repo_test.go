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

func Test_FindRadiusDir(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".radius"), 0o755))
	repo := filepath.Join(root, "repo")
	app := filepath.Join(repo, "apps", "web")
	require.NoError(t, os.MkdirAll(filepath.Join(app, "src"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))

	// No .radius in the repo: the one above the git root isn't the repo's.
	dir, ok := findRadiusDir(filepath.Join(app, "src"))
	require.True(t, ok)
	require.Equal(t, filepath.Join(repo, ".radius"), dir)

	// The nearest .radius on the way up wins.
	require.NoError(t, os.Mkdir(filepath.Join(app, ".radius"), 0o755))
	dir, ok = findRadiusDir(filepath.Join(app, "src"))
	require.True(t, ok)
	require.Equal(t, filepath.Join(app, ".radius"), dir)

	// A worktree's .git is a file.
	worktree := filepath.Join(root, "worktree")
	require.NoError(t, os.Mkdir(worktree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: x\n"), 0o644))
	dir, ok = findRadiusDir(worktree)
	require.True(t, ok)
	require.Equal(t, filepath.Join(worktree, ".radius"), dir)

	_, ok = findRadiusDir(filepath.Join(root, "elsewhere"))
	require.False(t, ok)
}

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
	dir := filepath.Join(t.TempDir(), ".radius")
	path, err := writeCloudFile(dir, testPlugin, testImage, "localhost:5000/plugin-widgets:dev")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "clouds", "widgets.yaml"), path)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, `# Written by rad cloud install localhost:5000/plugin-widgets:dev. Run it again to update this file. It never holds a credential.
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
`, string(data))

	// Running install again replaces the file.
	again := *testPlugin
	again.DisplayName = "Widgets Cloud"
	_, err = writeCloudFile(dir, &again, testImage, "x")
	require.NoError(t, err)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "displayName: Widgets Cloud\n")

	// A link could send the write outside the repo.
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "elsewhere.yaml"), path))
	_, err = writeCloudFile(dir, testPlugin, testImage, "x")
	require.ErrorContains(t, err, "isn't a regular file")
}

func Test_AddExtension(t *testing.T) {
	tests := []struct {
		name   string
		before string
		after  string
		err    string
	}{
		{
			name: "keeps comments and other entries",
			before: `{
  // The Radius types
  "experimentalFeaturesEnabled": { "extensibility": true },
  "extensions": {
    "radius": "br:ghcr.io/radius-project/bicep-types-radius:0.63", // pinned
    "aws": "br:public.ecr.aws/bicep/extensions/aws:latest"
  },
  "analyzers": { "core": { "enabled": false } }
}
`,
			after: `{
  // The Radius types
  "experimentalFeaturesEnabled": { "extensibility": true },
  "extensions": {
    "radius": "br:ghcr.io/radius-project/bicep-types-radius:0.63", // pinned
    "aws": "br:public.ecr.aws/bicep/extensions/aws:latest",
    "widgets": "./widgets.tgz"
  },
  "analyzers": { "core": { "enabled": false } }
}
`,
		},
		{
			name:   "replaces only its own entry",
			before: "{\n\t\"extensions\": {\n\t\t\"widgets\": \"./old.tgz\", // ours\n\t\t\"radius\": \"r\"\n\t}\n}\n",
			after:  "{\n\t\"extensions\": {\n\t\t\"widgets\": \"./widgets.tgz\", // ours\n\t\t\"radius\": \"r\"\n\t}\n}\n",
		},
		{
			name:   "adds extensions",
			before: "{\n  \"analyzers\": {}\n}\n",
			after:  "{\n  \"analyzers\": {},\n  \"extensions\": {\n    \"widgets\": \"./widgets.tgz\"\n  }\n}\n",
		},
		{
			name:   "an empty extensions",
			before: "{\n  \"extensions\": {}\n}\n",
			after:  "{\n  \"extensions\": {\n    \"widgets\": \"./widgets.tgz\"\n  }\n}\n",
		},
		{
			name:   "a comment after the last entry stays on its line",
			before: "{\n  \"extensions\": {\n    \"radius\": \"r\" // pinned\n    // more later\n  }\n}\n",
			after:  "{\n  \"extensions\": {\n    \"radius\": \"r\", // pinned\n    // more later\n    \"widgets\": \"./widgets.tgz\"\n  }\n}\n",
		},
		{
			name:   "one line",
			before: `{"extensions": {"radius": "r"}}`,
			after:  `{"extensions": {"radius": "r", "widgets": "./widgets.tgz"}}`,
		},
		{
			name:   "a trailing comma",
			before: "{\n  \"extensions\": {\n    \"radius\": \"r\",\n  },\n}\n",
			after:  "{\n  \"extensions\": {\n    \"radius\": \"r\",\n    \"widgets\": \"./widgets.tgz\",\n  },\n}\n",
		},
		{name: "not JSON", before: "{ \"extensions\": ", err: "can't be read"},
		{name: "not an object", before: "[]", err: "isn't a JSON object"},
		{name: "extensions isn't an object", before: `{"extensions": "x"}`, err: "extensions isn't an object"},
		{name: "the entry isn't a string", before: `{"extensions": {"widgets": {"path": "x"}}}`, err: "extensions.widgets isn't a string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bicepconfig.json")
			require.NoError(t, os.WriteFile(path, []byte(tt.before), 0o644))
			err := addExtension(path, "widgets", "./widgets.tgz")
			data, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				require.Equal(t, tt.before, string(data), "the file is left alone")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.after, string(data))
		})
	}

	t.Run("no file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".radius", "bicepconfig.json")
		require.NoError(t, addExtension(path, "widgets", "./widgets.tgz"))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "{\n  \"experimentalFeaturesEnabled\": {\n    \"extensibility\": true\n  },\n  \"extensions\": {\n    \"widgets\": \"./widgets.tgz\"\n  }\n}\n", string(data))
	})
}

func Test_ExtensionReference(t *testing.T) {
	radiusDir := filepath.Join(t.TempDir(), ".radius")
	for _, tt := range []struct{ target, want string }{
		{filepath.Join(radiusDir, "widgets.tgz"), "./widgets.tgz"},
		{filepath.Join(radiusDir, "ext", "widgets.tgz"), "./ext/widgets.tgz"},
		{filepath.Join(filepath.Dir(radiusDir), "widgets.tgz"), ""},
		{"br:example.azurecr.io/widgets:1.0", "br:example.azurecr.io/widgets:1.0"},
	} {
		require.Equal(t, tt.want, extensionReference(radiusDir, tt.target), tt.target)
	}
}
