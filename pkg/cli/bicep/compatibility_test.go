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

package bicep

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/radius-project/radius/pkg/cli/filesystem"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if os.Getenv("RADIUS_UNIT_BICEP_COMPILER") == "true" && len(os.Args) > 1 && os.Args[1] == "build" {
		if expected := os.Getenv("RADIUS_UNIT_BICEP_CONFIG"); expected != "" {
			index := slices.Index(os.Args, "--config")
			if index < 0 || index+1 >= len(os.Args) || os.Args[index+1] != expected {
				fmt.Fprintln(os.Stderr, "compiler did not receive the original configuration path")
				os.Exit(1) //nolint:forbidigo // Fail the compiler helper subprocess on incorrect arguments.
			}
		}
		fmt.Print(`{"resources":{"app":{"type":"Radius.Core/applications"}}}`)
		return
	}
	m.Run()
}

// Test_PrepareTemplate_ExactPinMatch exercises the real PrepareTemplate -> resolveRadiusExtensionPin
// path with a bicepconfig.json pinning an exact release, confirming the resolved pin resolves to the
// configured reference and reports no error -- the only input PrepareTemplate ever produces for an
// exact, successfully-read pin.
func Test_PrepareTemplate_ExactPinMatch(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "app.bicep")
	require.NoError(t, os.WriteFile(source, []byte("extension radius\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "bicepconfig.json"),
		[]byte(`{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`), 0600))
	compiler, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("BICEP", compiler)
	t.Setenv("RADIUS_UNIT_BICEP_COMPILER", "true")
	_, pin, err := newTestImpl().PrepareTemplate(t.Context(), source)
	require.NoError(t, err)
	require.Equal(t, "br:example.io/radius:0.60.2", pin.Reference)
	require.NoError(t, pin.Err)
}

func Test_PrepareTemplate_RemoteInheritedConfig(t *testing.T) {
	root := t.TempDir()
	baseDir := filepath.Join(root, "base")
	require.NoError(t, os.MkdirAll(baseDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "bicepconfig.json"),
		[]byte(`{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`), 0600))
	configPath := filepath.Join(root, "bicepconfig.json")
	require.NoError(t, os.WriteFile(configPath, []byte(`{"extends":"./base/bicepconfig.json"}`), 0600))
	workDir := filepath.Join(root, "nested")
	require.NoError(t, os.MkdirAll(workDir, 0700))
	t.Chdir(workDir)

	compiler, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("BICEP", compiler)
	t.Setenv("RADIUS_UNIT_BICEP_COMPILER", "true")
	t.Setenv("RADIUS_UNIT_BICEP_CONFIG", configPath)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "extension radius\n")
	}))
	defer server.Close()

	template, pin, err := newTestImpl().PrepareTemplate(t.Context(), server.URL+"/app.bicep")
	require.NoError(t, err)
	require.NotEmpty(t, template)
	require.Equal(t, "br:example.io/radius:0.60.2", pin.Reference)
	require.NoError(t, pin.Err)
}

func compatibilityTemplate(t *testing.T, text string) map[string]any {
	t.Helper()
	var template map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &template))
	return template
}

func Test_resolveRadiusExtensionPin(t *testing.T) {
	tests := []struct {
		name   string
		config string
		ref    string
		reason string
	}{
		{name: "exact pin", config: `{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`, ref: "br:example.io/radius:0.60.2"},
		{name: "channel pin", config: `{"extensions":{"radius":"br:example.io/radius:0.60"}}`, ref: "br:example.io/radius:0.60"},
		{name: "no configuration", reason: "no bicepconfig.json"},
		{name: "no radius alias", config: `{}`, reason: "no radius extension"},
		{name: "invalid configuration", config: `{"extensions":`, reason: "could not read the Radius pin"},
		{name: "non-string alias", config: `{"extensions":{"radius":true}}`, reason: "not a string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "bicepconfig.json"), []byte(tt.config), 0600))
			}
			source := filepath.Join(root, "nested", "app.bicep")
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0700))
			template := compatibilityTemplate(t, `{
				"metadata":{"_generator":{"name":"bicep","version":"0.32.4"}},
				"imports":{"Radius":{"provider":"Radius","version":"latest"}},
				"resources":{"app":{"type":"Radius.Core/applications@2025-08-01-preview"}}
			}`)
			pin := resolveRadiusExtensionPin(filesystem.NewOSFS(), source, "", template)
			require.Equal(t, tt.ref, pin.Reference)
			if tt.reason == "" {
				// An exact, successfully-read pin must never carry an error -- that is the signal
				// CheckCompatibility uses to decide whether a warning is warranted at all.
				require.NoError(t, pin.Err)
			} else {
				require.ErrorContains(t, pin.Err, tt.reason)
			}
			// PrepareTemplate must leave the template itself untouched; the pin is returned
			// out-of-band so generated manifests and published artifacts are not altered.
			require.NotContains(t, template, "_rad")
			metadata := template["metadata"].(map[string]any)
			require.Contains(t, metadata, "_generator")
		})
	}
}

func Test_readRadiusExtensionPin_Inheritance(t *testing.T) {
	tests := []struct {
		name   string
		leaf   string
		base   string
		ref    string
		reason string
	}{
		{name: "inherited pin", leaf: `{"extends":"./base/config.json"}`, base: `{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`, ref: "br:example.io/radius:0.60.2"},
		{name: "leaf overrides pin", leaf: `{"extends":"./base/config.json","extensions":{"radius":"br:example.io/radius:0.61.0"}}`, base: `{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`, ref: "br:example.io/radius:0.61.0"},
		{name: "null inherits pin", leaf: `{"extends":"./base/config.json","extensions":{"radius":null}}`, base: `{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`, ref: "br:example.io/radius:0.60.2"},
		{name: "empty pin does not inherit", leaf: `{"extends":"./base/config.json","extensions":{"radius":""}}`, base: `{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`, reason: "no radius extension reference"},
		{name: "missing parent", leaf: `{"extends":"./base/config.json"}`, reason: "could not read bicepconfig.json"},
		{name: "invalid parent", leaf: `{"extends":"./base/config.json"}`, base: `{"extensions":`, reason: "could not read the Radius pin"},
		{name: "cycle with a leaf pin", leaf: `{"extends":"./base/config.json","extensions":{"radius":"br:example.io/radius:0.60.2"}}`, base: `{"extends":"../bicepconfig.json"}`, reason: "extends cycle"},
		{name: "invalid extends", leaf: `{"extends":["./base/config.json"]}`, reason: "could not read the Radius pin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "bicepconfig.json"), []byte(tt.leaf), 0600))
			if tt.base != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "base"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(root, "base", "config.json"), []byte(tt.base), 0600))
			}
			ref, err := readRadiusExtensionPin(filesystem.NewOSFS(), filepath.Join(root, "app.bicep"), "")
			require.Equal(t, tt.ref, ref)
			if tt.reason == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.reason)
			}
		})
	}
}

func Test_readRadiusExtensionPin_ChainDepth(t *testing.T) {
	for _, count := range []int{64, 65} {
		t.Run(fmt.Sprintf("%d files", count), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for index := range count {
				config := fmt.Sprintf(`{"extends":"./config-%d.json"}`, index+1)
				if index == count-1 {
					config = `{"extensions":{"radius":"br:example.io/radius:0.60.2"}}`
				}
				require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("config-%d.json", index)), []byte(config), 0600))
			}
			ref, err := readRadiusExtensionPin(filesystem.NewOSFS(), filepath.Join(root, "app.bicep"), filepath.Join(root, "config-0.json"))
			if count == 64 {
				require.NoError(t, err)
				require.Equal(t, "br:example.io/radius:0.60.2", ref)
			} else {
				require.ErrorContains(t, err, "extends chain exceeds 64 files")
				require.Empty(t, ref)
			}
		})
	}
}

func Test_RadiusExtensionReferences(t *testing.T) {
	template := compatibilityTemplate(t, `{
		"resources":{
			"app":{"type":"Radius.Core/applications@2025-08-01-preview"},
			"module":{
				"type":"Microsoft.Resources/deployments",
				"properties":{"template":{"resources":[
					{"type":"Applications.Core/containers","apiVersion":"2023-10-01-preview"},
					{"type":"Applications.Core/containers","apiVersion":"2023-10-01-preview"}
				]}}
			},
			"data":{
				"type":"Microsoft.Storage/storageAccounts",
				"properties":{"template":{"resources":[{"type":"Radius.Core/environments"}]}}
			}
		}
	}`)
	pin := RadiusExtensionPin{Reference: "br:example.io/radius:0.60.2"}
	references := RadiusExtensionReferences(template, pin)
	require.Equal(t, []RadiusExtensionReference{
		{Reason: UnknownPinReason},
		{Reference: "br:example.io/radius:0.60.2"},
	}, references)
}

// Test_RadiusExtensionReferences_ExactPinMatch asserts that an exact, successfully-resolved pin
// produces a reference with no Reason -- the input that must never produce a warning.
func Test_RadiusExtensionReferences_ExactPinMatch(t *testing.T) {
	template := compatibilityTemplate(t, `{"resources":{"app":{"type":"Radius.Core/applications"}}}`)
	pin := RadiusExtensionPin{Reference: "br:example.io/radius:0.60.2"}
	require.Equal(t, []RadiusExtensionReference{{Reference: "br:example.io/radius:0.60.2"}}, RadiusExtensionReferences(template, pin))
}

func Test_RadiusExtensionReferences_PinReadError(t *testing.T) {
	template := compatibilityTemplate(t, `{"resources":{"app":{"type":"Radius.Core/applications"}}}`)
	pin := RadiusExtensionPin{Err: fmt.Errorf("no bicepconfig.json was found for the source")}
	require.Equal(t, []RadiusExtensionReference{{Reason: "no bicepconfig.json was found for the source"}}, RadiusExtensionReferences(template, pin))
}

func Test_RadiusExtensionReferences_NoRadius(t *testing.T) {
	template := compatibilityTemplate(t, `{"resources":[{"type":"Microsoft.Storage/storageAccounts"}]}`)
	pin := resolveRadiusExtensionPin(filesystem.NewOSFS(), "app.bicep", "", template)
	require.Empty(t, pin.Reference)
	require.NoError(t, pin.Err)
	require.Empty(t, RadiusExtensionReferences(template, pin))
}

// Test_RadiusExtensionReferences_SortTieBreak asserts the stable ordering used when two distinct
// references share an identical (empty) Reference but differ by Reason: a root resource whose pin
// could not be read, and a nested-module resource whose pin is unknown. Both sort keys collide on
// Reference, exercising the Reason-based tie-break.
func Test_RadiusExtensionReferences_SortTieBreak(t *testing.T) {
	template := compatibilityTemplate(t, `{
		"resources":{
			"app":{"type":"Radius.Core/applications"},
			"module":{
				"type":"Microsoft.Resources/deployments",
				"properties":{"template":{"resources":[{"type":"Radius.Core/environments"}]}}
			}
		}
	}`)
	pin := RadiusExtensionPin{Err: fmt.Errorf("no bicepconfig.json was found for the source")}
	references := RadiusExtensionReferences(template, pin)
	require.Equal(t, []RadiusExtensionReference{
		{Reason: "no bicepconfig.json was found for the source"},
		{Reason: UnknownPinReason},
	}, references)
}

func Test_resolveRadiusExtensionPin_ReadError(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "bicepconfig.json"), []byte("{}"), 0600))
	template := compatibilityTemplate(t, `{"resources":{"app":{"type":"Radius.Core/applications"}}}`)
	fs := flakyFS{FileSystem: filesystem.NewOSFS(), failReadSubstr: "bicepconfig.json"}
	pin := resolveRadiusExtensionPin(fs, filepath.Join(root, "app.bicep"), "", template)
	require.Empty(t, pin.Reference)
	require.ErrorContains(t, pin.Err, "readfile failed")
}

func Test_readRadiusExtensionPin_InvalidPath(t *testing.T) {
	path := "app.bicep"
	if runtime.GOOS == "windows" {
		path = "\x00"
	} else {
		if runtime.GOOS == "darwin" {
			// On macOS, filepath.Abs (via os.Getwd) can still resolve the working directory's path
			// after it has been removed, so this technique does not reliably force the error path
			// readRadiusExtensionPin is meant to exercise here.
			t.Skip("removing the working directory does not reliably fail filepath.Abs on darwin")
		}
		// Resolving a relative path fails when the working directory no longer exists.
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.Remove(dir))
	}
	_, err := readRadiusExtensionPin(filesystem.NewOSFS(), path, "")
	require.ErrorContains(t, err, "could not locate")
}

func Test_RadiusExtensionReferences_InvalidShapes(t *testing.T) {
	for _, template := range []map[string]any{
		nil,
		{},
		{"resources": true},
		{"resources": []any{"not a resource", map[string]any{}}},
		{"resources": map[string]any{
			"invalid": "not a resource",
			"module":  map[string]any{"type": "Microsoft.Resources/deployments"},
			"invalid-template": map[string]any{
				"type":       "Microsoft.Resources/deployments",
				"properties": map[string]any{"template": true},
			},
		}},
	} {
		require.Empty(t, RadiusExtensionReferences(template, RadiusExtensionPin{}))
	}
	template := compatibilityTemplate(t, `{
		"resources":[
			{"type":"Radius.Core/applications"},
			{"type":"Microsoft.Resources/deployments","properties":{"template":{
				"resources":[{"type":"Radius.Core/applications"}]
			}}}
		]
	}`)
	pin := RadiusExtensionPin{Reference: "br:example.io/radius:0.60.2"}
	require.Equal(t, []RadiusExtensionReference{
		{Reason: UnknownPinReason},
		{Reference: "br:example.io/radius:0.60.2"},
	}, RadiusExtensionReferences(template, pin))
}
