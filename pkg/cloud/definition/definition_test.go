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

package definition

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cloud/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

func bucketSchema() *rest.Schema {
	s := &rest.Schema{API: rest.API{Host: "storage.googleapis.com", BasePath: "storage/v1", ResourcePath: "b/{name}", CollectionPath: "b"}}
	s.TypeName = "GCP.Storage/Bucket"
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.Required = []string{"name", "location"}
	s.Properties = map[string]any{
		"name":     map[string]any{"type": "string"},
		"location": map[string]any{"type": "string"},
		"etag":     map[string]any{"type": "string"},
		"custom":   map[string]any{"$ref": "#/definitions/Custom"},
	}
	s.Definitions = map[string]any{"Custom": map[string]any{"type": "object", "properties": map[string]any{"dataLocations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}}}
	return s
}

func Test_ApplyFixes(t *testing.T) {
	t.Parallel()
	fixes := filepath.Join(t.TempDir(), "gcp-storage-bucket.yaml")
	require.NoError(t, os.WriteFile(fixes, []byte(`
sources: [https://cloud.google.com/storage/docs/json_api/v1/buckets]
readOnlyProperties:
  - {path: /properties/etag, source: https://cloud.google.com/storage/docs/json_api/v1/buckets}
createOnlyProperties: [/properties/location, /properties/etag]
removeRequired: [location]
unordered: [/properties/custom/dataLocations]
api: {waitAfterCreate: 60s}
`), 0o600))

	s, err := ApplyFixes(bucketSchema(), fixes)
	require.NoError(t, err)
	require.Equal(t, []string{"/properties/etag"}, s.ReadOnlyProperties)
	// A read-only property is never create-only.
	require.Equal(t, []string{"/properties/location"}, s.CreateOnlyProperties)
	require.Equal(t, []string{"name"}, s.Required)
	require.Equal(t, "60s", s.API.WaitAfterCreate)
	require.Equal(t, "storage.googleapis.com", s.API.Host)
	custom := s.Definitions["Custom"].(map[string]any)["properties"].(map[string]any)
	require.Equal(t, false, custom["dataLocations"].(map[string]any)["insertionOrder"])
}

func Test_Validate_Refuses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		edit func(d *Definition)
		want string
	}{
		{"a name Radius uses", func(d *Definition) { d.Name = "aws" }, `the name "aws" is in use by Radius`},
		{"a namespace Radius uses", func(d *Definition) { d.Namespace = "Azure" }, `the namespace "Azure" is in use by Radius`},
		{"a type outside the namespace", func(d *Definition) { d.Types[0].TypeName = "AWS.S3/Bucket" }, "not in the namespace GCP"},
		{"a name the cloud picks", func(d *Definition) { d.Types[0].ServerAssignedName = true }, "a name the cloud picks"},
		{"reset on delete", func(d *Definition) { d.Types[0].Metadata.OnDelete = cloudresource.OnDeleteReset }, "resets on delete"},
		{"a type twice", func(d *Definition) { d.Types = append(d.Types, bucketSchema()) }, "in the definition twice"},
		{"an identity scope that isn't a scope segment", func(d *Definition) { d.Types[0].Metadata.IdentityScope = "global" }, `must be a scope segment in the singular, such as project, not "global"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &Definition{Name: "gcp", Namespace: "GCP", Scope: []string{"projects"}, Types: []*rest.Schema{bucketSchema()}}
			require.NoError(t, d.Validate())
			tc.edit(d)
			require.ErrorContains(t, d.Validate(), tc.want)
		})
	}
}
