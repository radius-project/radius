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

package generate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
	"github.com/radius-project/radius/pkg/cloudprovider/sdk/rest"
)

// Files are what Generate writes, by path relative to the manifest.
type Files map[string][]byte

// Generate builds the manifest's type schemas and Bicep extension. Each type's schema file is
// <types>/<namespace>-<service>-<kind>.json, and the extension is in <bicep>/.
func Generate(m *manifest.Manifest) (Files, error) {
	files := Files{}
	resources := []*Resource{}
	if m.Generate == nil {
		return nil, fmt.Errorf("the manifest has no generate block")
	}
	for _, spec := range m.Generate.OpenAPI {
		loader := openapi3.NewLoader()
		loader.IsExternalRefsAllowed = false
		doc, err := loader.LoadFromFile(m.Path(spec.Spec))
		if err != nil {
			return nil, fmt.Errorf("failed to read %s: %w", spec.Spec, err)
		}
		for _, gt := range spec.Types {
			if !strings.HasPrefix(gt.Type, m.Namespace+".") {
				return nil, fmt.Errorf("the type %s is not in the namespace %s", gt.Type, m.Namespace)
			}
			s, definitions, err := fromOpenAPI(doc, spec, gt)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", gt.Type, err)
			}
			if gt.Overrides != "" {
				if s, err = applyOverrides(s, m.Path(gt.Overrides)); err != nil {
					return nil, fmt.Errorf("%s: %w", gt.Type, err)
				}
			}
			if err := s.Validate(); err != nil {
				return nil, fmt.Errorf("%s: the generated schema is not valid: %w", gt.Type, err)
			}
			data, err := json.MarshalIndent(s, "", "  ")
			if err != nil {
				return nil, err
			}
			files[filepath.Join(m.Types, fileName(gt.Type)+".json")] = append(data, '\n')

			resource, err := resourceOf(s, definitions)
			if err != nil {
				return nil, err
			}
			resources = append(resources, resource)
		}
	}

	scopeExample := "/planes/" + m.Name + "/" + m.Name
	for _, segment := range m.Scope {
		scopeExample += "/" + segment + "/{" + manifest.Singular(segment) + "}"
	}
	bicep, err := BicepFiles(Extension{Name: m.Name, Version: m.Version, DisplayName: m.DisplayName, ScopeExample: scopeExample}, resources)
	if err != nil {
		return nil, err
	}
	for path, data := range bicep {
		files[filepath.Join(m.Bicep, path)] = data
	}
	return files, nil
}

// Write writes files under dir.
func (f Files) Write(dir string) error {
	for _, path := range f.Paths() {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, f[path], 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Paths returns the paths in order.
func (f Files) Paths() []string {
	paths := []string{}
	for path := range f {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

// Diff returns the paths whose content under dir differs from f, for a check that generated files are current.
func (f Files) Diff(dir string) []string {
	changed := []string{}
	for _, path := range f.Paths() {
		data, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil || !bytes.Equal(data, f[path]) {
			changed = append(changed, path)
		}
	}
	return changed
}

// fileName returns the schema file's name of a type, such as stackit-objectstorage-bucket.
func fileName(typeName string) string {
	return strings.ToLower(strings.NewReplacer(".", "-", "/", "-").Replace(typeName))
}

// applyOverrides merges an overrides file onto a schema: lists of pointers are added to, and every other field is
// replaced, with the api block merged field by field.
//
//	readOnlyProperties: [/properties/region]
//	createOnlyProperties: [/properties/objectLockEnabled]
//	metadata: {identityScope: project}
//	api: {waitAfterCreate: 30s}
func applyOverrides(s *rest.Schema, path string) (*rest.Schema, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	overrides := map[string]any{}
	if err := yaml.Unmarshal(data, &overrides); err != nil {
		return nil, fmt.Errorf("failed to read the overrides %s: %w", path, err)
	}
	current := map[string]any{}
	raw, _ := json.Marshal(s)
	_ = json.Unmarshal(raw, &current)
	for key, value := range overrides {
		switch key {
		case "readOnlyProperties", "createOnlyProperties", "writeOnlyProperties", "required":
			list, _ := current[key].([]any)
			for _, v := range value.([]any) {
				if !slices.Contains(list, v) {
					list = append(list, v)
				}
			}
			current[key] = list
		case "removeCreateOnlyProperties", "removeRequired":
			target := map[string]string{"removeCreateOnlyProperties": "createOnlyProperties", "removeRequired": "required"}[key]
			list, _ := current[target].([]any)
			current[target] = slices.DeleteFunc(list, func(v any) bool { return slices.Contains(value.([]any), v) })
		case "api":
			api, _ := current["api"].(map[string]any)
			for k, v := range value.(map[string]any) {
				api[k] = v
			}
		default:
			current[key] = value
		}
	}
	// A read-only property is never create-only or required.
	readOnly, _ := current["readOnlyProperties"].([]any)
	for _, key := range []string{"createOnlyProperties"} {
		list, _ := current[key].([]any)
		current[key] = slices.DeleteFunc(list, func(v any) bool { return slices.Contains(readOnly, v) })
	}
	required, _ := current["required"].([]any)
	current["required"] = slices.DeleteFunc(required, func(v any) bool { return slices.Contains(readOnly, any("/properties/"+fmt.Sprint(v))) })
	for _, key := range []string{"readOnlyProperties", "createOnlyProperties", "writeOnlyProperties"} {
		if list, ok := current[key].([]any); ok {
			slices.SortFunc(list, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		}
	}
	raw, _ = json.Marshal(current)
	out := &rest.Schema{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, err
	}
	return out, nil
}

// resourceOf returns the Bicep model of a schema.
func resourceOf(s *rest.Schema, definitions map[string]*Property) (*Resource, error) {
	properties := map[string]*Property{}
	raw, _ := json.Marshal(s.Properties)
	if err := json.Unmarshal(raw, &properties); err != nil {
		return nil, err
	}
	return &Resource{
		TypeName:            s.TypeName,
		Properties:          properties,
		Definitions:         definitions,
		Required:            s.Required,
		PrimaryIdentifier:   s.PrimaryIdentifier,
		ReadOnlyProperties:  s.ReadOnlyProperties,
		WriteOnlyProperties: s.WriteOnlyProperties,
	}, nil
}

func toMap[T any](v T) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	return out, json.Unmarshal(raw, &out)
}
