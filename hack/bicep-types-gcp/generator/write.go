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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

const (
	// DefaultRoot is the generator's directory, relative to the repository root.
	DefaultRoot = "hack/bicep-types-gcp"

	// DefaultSchemasDir is where the Radius schemas the GCP cloud provider serves are written, relative to the repository root.
	DefaultSchemasDir = "hack/bicep-types-gcp/generated/schemas"

	// generatedDir holds the Bicep types under the generator's directory.
	generatedDir = "generated"

	schemaFilePrefix = "gcp-"
)

// Options says where the generator reads and writes.
type Options struct {
	// Root is the generator's directory, with catalog.yaml, inputs, overrides and generated.
	Root string

	// SchemasDir is the directory the Radius schemas are written to.
	SchemasDir string
}

// Output is what one run generates.
type Output struct {
	// Schemas holds each Radius schema file by name, such as gcp-pubsub-topic.json.
	Schemas map[string][]byte

	// Bicep holds each Bicep types file by its path under the generated directory, such as index.json.
	Bicep map[string][]byte
}

// Generate builds the Radius schemas and the Bicep types from the vendored inputs, without writing anything.
func Generate(options Options) (*Output, error) {
	catalog, err := LoadCatalog(options.Root)
	if err != nil {
		return nil, err
	}
	inputs, err := readInputs(options.Root, catalog)
	if err != nil {
		return nil, err
	}
	if err := checkOverrideFiles(options.Root, catalog); err != nil {
		return nil, err
	}

	protoFiles := []string{}
	for _, t := range catalog.Types {
		if t.Proto != "" && !slices.Contains(protoFiles, t.Proto) {
			protoFiles = append(protoFiles, t.Proto)
		}
	}
	compiled, err := compileProtos(context.Background(), inputs, protoFiles)
	if err != nil {
		return nil, err
	}

	documents := map[string]*discoveryDocument{}
	output := &Output{Schemas: map[string][]byte{}}
	schemas := []*schema.Schema{}
	for _, t := range catalog.Types {
		doc := documents[t.Discovery]
		if doc == nil {
			if doc, err = readDiscovery(inputs, t.Discovery); err != nil {
				return nil, err
			}
			documents[t.Discovery] = doc
		}
		var proto *protoType
		if t.Proto != "" {
			if proto, err = readProtoType(compiled[t.Proto], t.Kind()); err != nil {
				return nil, fmt.Errorf("%s: %w", t.Type, err)
			}
		}
		override, err := readOverride(options.Root, t)
		if err != nil {
			return nil, err
		}
		s, err := buildSchema(t, doc, proto, override)
		if err != nil {
			return nil, err
		}
		schemas = append(schemas, s)
		if output.Schemas[t.SchemaFile()], err = marshal(s); err != nil {
			return nil, err
		}
	}
	if output.Bicep, err = bicepFiles(catalog, schemas); err != nil {
		return nil, err
	}
	return output, nil
}

// Write generates and replaces the generated files on disk.
func Write(options Options) error {
	output, err := Generate(options)
	if err != nil {
		return err
	}
	generated := filepath.Join(options.Root, generatedDir)
	if err := os.RemoveAll(generated); err != nil {
		return err
	}
	for file, data := range output.Bicep {
		target := filepath.Join(generated, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return err
		}
	}
	// The schemas directory may hold files the generator doesn't own, so only generated schemas are replaced.
	if err := os.MkdirAll(options.SchemasDir, 0o755); err != nil {
		return err
	}
	existing, err := generatedSchemaFiles(os.DirFS(options.SchemasDir))
	if err != nil {
		return err
	}
	for _, name := range existing {
		if err := os.Remove(filepath.Join(options.SchemasDir, name)); err != nil {
			return err
		}
	}
	for name, data := range output.Schemas {
		if err := os.WriteFile(filepath.Join(options.SchemasDir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Diff compares what Generate builds with the files on disk, and returns the paths that differ, are missing or are
// left over.
func Diff(options Options) ([]string, error) {
	output, err := Generate(options)
	if err != nil {
		return nil, err
	}
	differ := []string{}
	compare := func(fsys fs.FS, label string, want map[string][]byte, have []string) error {
		for _, name := range sortedKeys(want) {
			data, err := fs.ReadFile(fsys, name)
			if err != nil || !bytes.Equal(data, want[name]) {
				differ = append(differ, path.Join(label, name))
			}
		}
		for _, name := range have {
			if _, ok := want[name]; !ok {
				differ = append(differ, path.Join(label, name))
			}
		}
		return nil
	}
	schemasFS := os.DirFS(options.SchemasDir)
	have, err := generatedSchemaFiles(schemasFS)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	_ = compare(schemasFS, filepath.ToSlash(options.SchemasDir), output.Schemas, have)

	generatedFS := os.DirFS(filepath.Join(options.Root, generatedDir))
	have = []string{}
	_ = fs.WalkDir(generatedFS, ".", func(file string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			have = append(have, file)
		}
		return nil
	})
	_ = compare(generatedFS, path.Join(filepath.ToSlash(options.Root), generatedDir), output.Bicep, have)
	return differ, nil
}

// generatedSchemaFiles lists the schema files the generator owns in a directory.
func generatedSchemaFiles(fsys fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), schemaFilePrefix) && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// checkOverrideFiles fails on an override file for a type the catalog doesn't list, such as one left after a rename.
func checkOverrideFiles(root string, catalog *Catalog) error {
	entries, err := os.ReadDir(filepath.Join(root, overridesDir))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, t := range catalog.Types {
		known[t.OverrideFile()] = true
	}
	for _, entry := range entries {
		if !known[entry.Name()] {
			return fmt.Errorf("the override %s is for no type in the catalog", entry.Name())
		}
	}
	return nil
}

func marshal(v any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}
