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
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

// The tests run in the generator package directory.
var testOptions = Options{Root: "..", SchemasDir: filepath.Join("..", "..", "..", "pkg", "gcp", "schemas", "types")}

func TestGeneratedUpToDate(t *testing.T) {
	differ, err := Diff(testOptions)
	require.NoError(t, err)
	require.Empty(t, differ, "the generated GCP schemas or Bicep types are stale. Run make generate-gcp-types")
}

// TestSchemasMatchUCPShape reads the generated schemas the way UCP does (pkg/cloudprovider/sdk/rest.LoadFS), with unknown fields
// rejected, and checks the rules UCP validates, so the generator can't drift from the shape UCP loads.
func TestSchemasMatchUCPShape(t *testing.T) {
	entries, err := os.ReadDir(testOptions.SchemasDir)
	require.NoError(t, err)
	all := map[string]*schema.Schema{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(testOptions.SchemasDir, entry.Name()))
		require.NoError(t, err)
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		s := &schema.Schema{}
		require.NoError(t, decoder.Decode(s), entry.Name())
		requireValidForUCP(t, s)
		all[s.TypeName] = s
	}

	bucket := all["GCP.Storage/Bucket"]
	require.NotNil(t, bucket)
	require.Equal(t, schema.API{
		Host: "storage.googleapis.com", BasePath: "storage/v1", ResourcePath: "b/{name}", CollectionPath: "b",
		Create:    schema.CreateAPI{Method: "POST", Target: schema.CreateOnCollection, Query: map[string]string{"project": "{project}"}},
		Update:    schema.UpdateAPI{Method: "PATCH", Mask: schema.MaskNone},
		Operation: schema.OperationNone, ListField: "items",
	}, bucket.API)
	require.Contains(t, bucket.ReadOnlyProperties, "/properties/id")
	require.Contains(t, bucket.ReadOnlyProperties, "/properties/timeCreated")
	require.Contains(t, bucket.CreateOnlyProperties, "/properties/location")
	require.NotContains(t, bucket.CreateOnlyProperties, "/properties/storageClass")
	require.Equal(t, schema.IdentityScopeProject, bucket.Metadata.IdentityScope)
	require.Equal(t, map[string]string{
		"/properties/location":                              "$uppercase(location)",
		"/properties/customPlacementConfig/dataLocations/*": "$uppercase(dataLocations)",
	}, bucket.PropertyTransform)
	dataLocations, err := resolvePointer(bucket, "/properties/customPlacementConfig/dataLocations")
	require.NoError(t, err)
	require.NotNil(t, dataLocations.InsertionOrder)
	require.False(t, *dataLocations.InsertionOrder)

	topic := all["GCP.PubSub/Topic"]
	require.NotNil(t, topic)
	require.Equal(t, schema.API{
		Host: "pubsub.googleapis.com", BasePath: "v1", ResourcePath: "projects/{project}/topics/{name}",
		CollectionPath: "projects/{project}/topics", FullName: true,
		Create:    schema.CreateAPI{Method: "PUT", Target: schema.CreateOnResource},
		Update:    schema.UpdateAPI{Method: "PATCH", Mask: schema.MaskInBody, BodyField: "topic"},
		Operation: schema.OperationNone, WaitAfterCreate: "60s", ListField: "topics",
	}, topic.API)
	// The full name is a read-only output that a subscription's topic takes.
	require.Contains(t, topic.ReadOnlyProperties, "/properties/id")
	require.Contains(t, topic.ReadOnlyProperties, "/properties/state")
	// tags is INPUT_ONLY and IMMUTABLE in the proto.
	require.Contains(t, topic.WriteOnlyProperties, "/properties/tags")
	require.Contains(t, topic.CreateOnlyProperties, "/properties/tags")

	subscription := all["GCP.PubSub/Subscription"]
	require.NotNil(t, subscription)
	require.Equal(t, []string{"name", "topic"}, subscription.Required)
	require.Equal(t, "subscription", subscription.API.Update.BodyField)
	for _, pointer := range []string{"/properties/name", "/properties/topic", "/properties/filter", "/properties/enableMessageOrdering"} {
		require.Contains(t, subscription.CreateOnlyProperties, pointer)
	}
	// A proto field behavior inside a nested message reaches its path.
	require.Contains(t, subscription.ReadOnlyProperties, "/properties/bigqueryConfig/state")
}

// requireValidForUCP checks what pkg/cloudprovider/sdk/rest.Schema.Validate checks.
func requireValidForUCP(t *testing.T, s *schema.Schema) {
	t.Helper()
	require.NotEmpty(t, s.TypeName)
	require.Equal(t, []string{"/properties/name"}, s.PrimaryIdentifier, s.TypeName)
	for _, list := range [][]string{s.PrimaryIdentifier, s.ReadOnlyProperties, s.CreateOnlyProperties, s.WriteOnlyProperties} {
		for _, pointer := range list {
			require.True(t, strings.HasPrefix(pointer, "/properties/"), "%s: %s", s.TypeName, pointer)
			_, err := resolvePointer(s, pointer)
			require.NoError(t, err, "%s: %s", s.TypeName, pointer)
		}
	}
	require.NotEmpty(t, s.API.Host, s.TypeName)
	require.Contains(t, s.API.ResourcePath, "{name}", s.TypeName)
	require.Contains(t, []schema.CreateTarget{schema.CreateOnCollection, schema.CreateOnResource}, s.API.Create.Target, s.TypeName)
	if s.API.Create.Target == schema.CreateOnCollection {
		require.NotEmpty(t, s.API.CollectionPath, s.TypeName)
	}
	require.Contains(t, []schema.MaskLocation{schema.MaskInQuery, schema.MaskInBody, schema.MaskNone}, s.API.Update.Mask, s.TypeName)
	require.Contains(t, []schema.OperationStyle{schema.OperationNone, schema.OperationLongRunning}, s.API.Operation, s.TypeName)
	if s.API.WaitAfterCreate != "" {
		_, err := time.ParseDuration(s.API.WaitAfterCreate)
		require.NoError(t, err, s.TypeName)
	}
}

// TestGeneratorImportsNoRadiusCode keeps the generator movable to its own repository.
func TestGeneratorImportsNoRadiusCode(t *testing.T) {
	const self = "github.com/radius-project/radius/hack/bicep-types-gcp"
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			imported, _ := strconv.Unquote(spec.Path.Value)
			if strings.HasPrefix(imported, "github.com/radius-project/radius") && imported != self && !strings.HasPrefix(imported, self+"/") {
				return fmt.Errorf("%s imports %s. The generator must not depend on Radius code", path, imported)
			}
		}
		return nil
	})
	require.NoError(t, err)
}

// copyRoot copies the generator's catalog, inputs and overrides to a temporary directory a test can change.
func copyRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{inputsDir, overridesDir} {
		require.NoError(t, os.CopyFS(filepath.Join(root, name), os.DirFS(filepath.Join("..", name))), name)
	}
	catalog, err := os.ReadFile(filepath.Join("..", "catalog.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "catalog.yaml"), catalog, 0o644))
	return root
}

func TestOverrideErrors(t *testing.T) {
	cases := map[string]struct {
		override string
		message  string
	}{
		"unknown pointer":    {"readOnly: [/properties/doesNotExist]", "has no property doesNotExist"},
		"already set":        {"readOnly: [/properties/state]", "already in the generated set"},
		"unknown field":      {"readonly: [/properties/state]", "field readonly not found"},
		"bad wait":           {"waitAfterCreate: soon", "isn't a duration"},
		"bad scope":          {"metadata: {identityScope: region}", "unknown identityScope"},
		"write and read":     {"writeOnly: [/properties/state]", "both read-only and write-only"},
		"pointer not prop":   {"createOnly: [/name]", "isn't under /properties/"},
		"transform function": {"propertyTransform: {/properties/kmsKeyName: '$trim(kmsKeyName)'}", "UCP evaluates only"},
		"transform no call":  {"propertyTransform: {/properties/kmsKeyName: kmsKeyName}", "calls no function"},
		"transform object":   {"propertyTransform: {/properties/labels: '$lowercase(labels)'}", "applies to a string"},
		"transform map":      {"propertyTransform: {/properties/labels/*: '$lowercase(labels)'}", "not a map's values"},
		"unordered object":   {"unordered: [/properties/labels]", "isn't an array"},
		"unordered item":     {"unordered: [/properties/messageTransforms/*]", "not a property"},
		"transform readOnly": {"propertyTransform: {/properties/state: '$lowercase(state)'}", "is read-only"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := copyRoot(t)
			require.NoError(t, os.WriteFile(filepath.Join(root, overridesDir, "pubsub-topic.yaml"), []byte(c.override), 0o644))
			_, err := Generate(Options{Root: root})
			require.ErrorContains(t, err, c.message)
		})
	}
}

func TestEditedInputFails(t *testing.T) {
	root := copyRoot(t)
	file := filepath.Join(root, inputsDir, "discovery", "pubsub-v1.json")
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, append(data, ' '), 0o644))
	_, err = Generate(Options{Root: root})
	require.ErrorContains(t, err, "doesn't match its hash")
}

func TestUpdateInputsFollowsImports(t *testing.T) {
	root := t.TempDir()
	catalog := `extension: {name: gcp, version: 0.1.0}
googleapis: 1111111111111111111111111111111111111111
discovery: 2222222222222222222222222222222222222222
types:
  - {type: GCP.Example/Widget, discovery: example/v1, proto: google/example/v1/example.proto}
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "catalog.yaml"), []byte(catalog), 0o644))
	served := map[string]string{
		"https://raw.githubusercontent.com/googleapis/google-api-go-client/2222222222222222222222222222222222222222/example/v1/example-api.json": `{}`,
		"https://raw.githubusercontent.com/googleapis/googleapis/1111111111111111111111111111111111111111/google/example/v1/example.proto":       "import \"google/api/field_behavior.proto\";\nimport \"google/protobuf/duration.proto\";\n",
		"https://raw.githubusercontent.com/googleapis/googleapis/1111111111111111111111111111111111111111/google/api/field_behavior.proto":       "syntax = \"proto3\";\n",
	}
	fetch := func(_ context.Context, url string) ([]byte, error) {
		data, ok := served[url]
		if !ok {
			return nil, fmt.Errorf("unexpected download %s", url)
		}
		return []byte(data), nil
	}
	require.NoError(t, UpdateInputs(t.Context(), root, fetch))

	loaded, err := LoadCatalog(root)
	require.NoError(t, err)
	inputs, err := readInputs(root, loaded)
	require.NoError(t, err)
	files := []string{}
	require.NoError(t, fs.WalkDir(inputs, ".", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, path)
		}
		return err
	}))
	// google/protobuf files come with the compiler, so they aren't downloaded.
	require.Equal(t, []string{
		"discovery/example-v1.json",
		"googleapis/google/api/field_behavior.proto",
		"googleapis/google/example/v1/example.proto",
		"lock.yaml",
	}, files)
}
