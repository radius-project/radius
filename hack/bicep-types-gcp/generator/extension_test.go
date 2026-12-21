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

package generator

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const sampleTemplate = `extension gcp with {
  scope: '/planes/gcp/gcp/projects/contoso-dev/locations/us-central1'
}

resource uploads 'GCP.Storage/Bucket@v1' = {
  alias: 'uploads'
  properties: {
    name: 'contoso-uploads-7f3a'
    location: 'US-CENTRAL1'
    iamConfiguration: {
      uniformBucketLevelAccess: {
        enabled: true
      }
    }
  }
}

resource jobs 'GCP.PubSub/Topic@v1' = {
  alias: 'jobs'
  properties: {
    name: 'jobs'
  }
}

resource worker 'GCP.PubSub/Subscription@v1' = {
  alias: 'jobs-worker'
  properties: {
    name: 'jobs-worker'
    topic: jobs.properties.id
    ackDeadlineSeconds: 20
  }
}
`

// TestExtensionCompiles packages the generated types as a Bicep extension and compiles templates with it. It needs
// the Bicep CLI: BICEP_PATH, or bicep on PATH. CI installs the version Radius pins.
func TestExtensionCompiles(t *testing.T) {
	bicep := os.Getenv("BICEP_PATH")
	if bicep == "" {
		var err error
		if bicep, err = exec.LookPath("bicep"); err != nil {
			t.Skip("the Bicep CLI is required: set BICEP_PATH or put bicep on PATH")
		}
	}
	version, err := exec.Command(bicep, "--version").Output()
	require.NoError(t, err)
	t.Logf("using %s", bytes.TrimSpace(version))

	directory := t.TempDir()
	publish := exec.Command(bicep, "publish-extension", filepath.Join("..", generatedDir, "index.json"), "--target", filepath.Join(directory, "gcp.tgz"))
	output, err := publish.CombinedOutput()
	require.NoError(t, err, string(output))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "bicepconfig.json"), []byte(`{"extensions": {"gcp": "./gcp.tgz"}}`), 0o644))

	build := func(t *testing.T, source string) (map[string]any, string, error) {
		file := filepath.Join(directory, t.Name()[len("TestExtensionCompiles/"):]+".bicep")
		require.NoError(t, os.WriteFile(file, []byte(source), 0o644))
		var stdout, stderr bytes.Buffer
		command := exec.Command(bicep, "build", file, "--stdout")
		command.Stdout, command.Stderr = &stdout, &stderr
		err := command.Run()
		template := map[string]any{}
		if err == nil {
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &template))
		}
		return template, stderr.String(), err
	}

	t.Run("sample", func(t *testing.T) {
		template, diagnostics, err := build(t, sampleTemplate)
		require.NoError(t, err, diagnostics)
		require.Empty(t, diagnostics)

		expected := `{
  "imports": {
    "gcp": {
      "provider": "gcp",
      "version": "0.1.0",
      "config": {"scope": "/planes/gcp/gcp/projects/contoso-dev/locations/us-central1"}
    }
  },
  "resources": {
    "uploads": {
      "import": "gcp",
      "type": "GCP.Storage/Bucket@v1",
      "properties": {
        "alias": "uploads",
        "properties": {
          "name": "contoso-uploads-7f3a",
          "location": "US-CENTRAL1",
          "iamConfiguration": {"uniformBucketLevelAccess": {"enabled": true}}
        }
      }
    },
    "jobs": {
      "import": "gcp",
      "type": "GCP.PubSub/Topic@v1",
      "properties": {"alias": "jobs", "properties": {"name": "jobs"}}
    },
    "worker": {
      "import": "gcp",
      "type": "GCP.PubSub/Subscription@v1",
      "properties": {
        "alias": "jobs-worker",
        "properties": {"name": "jobs-worker", "topic": "[reference('jobs').properties.id]", "ackDeadlineSeconds": 20}
      },
      "dependsOn": ["jobs"]
    }
  }
}`
		want := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(expected), &want))
		require.Equal(t, want["imports"], template["imports"])
		require.Equal(t, want["resources"], template["resources"])
	})

	t.Run("noConfig", func(t *testing.T) {
		template, diagnostics, err := build(t, "extension gcp\n\nresource jobs 'GCP.PubSub/Topic@v1' = {\n  alias: 'jobs'\n  properties: {\n    name: 'jobs'\n  }\n}\n")
		require.NoError(t, err, diagnostics)
		require.Empty(t, diagnostics)
		require.Equal(t, map[string]any{"provider": "gcp", "version": "0.1.0"}, template["imports"].(map[string]any)["gcp"])
	})

	t.Run("unknownConfig", func(t *testing.T) {
		_, diagnostics, err := build(t, "extension gcp with {\n  region: 'us-central1'\n}\n")
		require.Error(t, err)
		require.Contains(t, diagnostics, `The property "region" is not allowed on objects of type "configuration"`)
	})

	t.Run("noAlias", func(t *testing.T) {
		_, diagnostics, err := build(t, "extension gcp\n\nresource jobs 'GCP.PubSub/Topic@v1' = {\n  properties: {\n    name: 'jobs'\n  }\n}\n")
		require.Error(t, err)
		require.Contains(t, diagnostics, `missing the following required properties: "alias"`)
	})

	t.Run("readOnly", func(t *testing.T) {
		_, diagnostics, err := build(t, "extension gcp\n\nresource jobs 'GCP.PubSub/Topic@v1' = {\n  alias: 'jobs'\n  properties: {\n    name: 'jobs'\n    id: 'projects/p/topics/jobs'\n  }\n}\n")
		require.NoError(t, err)
		require.Contains(t, diagnostics, `The property "id" is read-only`)
	})
}
