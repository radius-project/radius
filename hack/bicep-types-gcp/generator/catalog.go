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

// Package generator builds the Radius schemas and the Bicep types of GCP resource types from Google's API protos,
// Discovery documents and hand-reviewed overrides.
//
// The package must not import Radius code, so it can move to its own repository with the schemas it generates.
package generator

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Catalog is catalog.yaml: the types to generate and the pinned inputs.
type Catalog struct {
	Extension struct {
		Name    string `yaml:"name"`
		Version string `yaml:"version"`
	} `yaml:"extension"`

	// Googleapis is the googleapis/googleapis commit the protos are read at.
	Googleapis string `yaml:"googleapis"`

	// Discovery is the googleapis/google-api-go-client commit the Discovery documents are read at.
	Discovery string `yaml:"discovery"`

	Types []CatalogType `yaml:"types"`
}

// CatalogType is one type in the catalog.
type CatalogType struct {
	// Type is the Radius type name, such as GCP.PubSub/Topic.
	Type string `yaml:"type"`

	// Discovery is the Discovery document, such as pubsub/v1.
	Discovery string `yaml:"discovery"`

	// Proto is the googleapis proto file that defines the type's message, such as google/pubsub/v1/pubsub.proto.
	Proto string `yaml:"proto"`
}

// APIVersion is the version every generated type has in Bicep, as in GCP.PubSub/Topic@v1.
const APIVersion = "v1"

var (
	typeNamePattern  = regexp.MustCompile(`^GCP\.[A-Z][A-Za-z0-9]*/[A-Z][A-Za-z0-9]*$`)
	commitPattern    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	discoveryPattern = regexp.MustCompile(`^[a-z][a-z0-9]*/v[0-9][a-z0-9]*$`)
)

// Kind returns the type's kind, such as Topic, which is also its Discovery schema and proto message name.
func (t CatalogType) Kind() string {
	return t.Type[strings.Index(t.Type, "/")+1:]
}

// Service returns the type's service, such as PubSub.
func (t CatalogType) Service() string {
	return strings.TrimPrefix(t.Type[:strings.Index(t.Type, "/")], "GCP.")
}

// SchemaFile returns the file name of the type's Radius schema, such as gcp-pubsub-topic.json.
func (t CatalogType) SchemaFile() string {
	return strings.ToLower(strings.NewReplacer(".", "-", "/", "-").Replace(t.Type)) + ".json"
}

// OverrideFile returns the file name of the type's override, such as pubsub-topic.yaml.
func (t CatalogType) OverrideFile() string {
	return strings.ToLower(t.Service()+"-"+t.Kind()) + ".yaml"
}

// LoadCatalog reads catalog.yaml from the generator's root directory.
func LoadCatalog(root string) (*Catalog, error) {
	data, err := os.ReadFile(filepath.Join(root, "catalog.yaml"))
	if err != nil {
		return nil, fmt.Errorf("failed to read the catalog: %w", err)
	}
	catalog := &Catalog{}
	if err := decodeStrict(data, catalog); err != nil {
		return nil, fmt.Errorf("the catalog is not valid: %w", err)
	}
	if err := catalog.validate(); err != nil {
		return nil, fmt.Errorf("the catalog is not valid: %w", err)
	}
	return catalog, nil
}

func (c *Catalog) validate() error {
	if c.Extension.Name == "" || c.Extension.Version == "" {
		return fmt.Errorf("extension.name and extension.version are required")
	}
	if !commitPattern.MatchString(c.Googleapis) {
		return fmt.Errorf("googleapis must be a full commit SHA, not %q", c.Googleapis)
	}
	if !commitPattern.MatchString(c.Discovery) {
		return fmt.Errorf("discovery must be a full commit SHA, not %q", c.Discovery)
	}
	if len(c.Types) == 0 {
		return fmt.Errorf("types is empty")
	}
	seen := map[string]bool{}
	for _, t := range c.Types {
		if !typeNamePattern.MatchString(t.Type) {
			return fmt.Errorf("type %q is not GCP.<Service>/<Kind>", t.Type)
		}
		if seen[strings.ToLower(t.Type)] {
			return fmt.Errorf("type %s is listed twice", t.Type)
		}
		seen[strings.ToLower(t.Type)] = true
		if !discoveryPattern.MatchString(t.Discovery) {
			return fmt.Errorf("type %s: discovery must be <api>/<version>, such as pubsub/v1, not %q", t.Type, t.Discovery)
		}
		if t.Proto != "" && (!strings.HasPrefix(t.Proto, "google/") || !strings.HasSuffix(t.Proto, ".proto")) {
			return fmt.Errorf("type %s: proto must be a googleapis path such as google/pubsub/v1/pubsub.proto, not %q", t.Type, t.Proto)
		}
	}
	return nil
}

// decodeStrict decodes YAML and fails on fields out doesn't have.
func decodeStrict(data []byte, out any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	return decoder.Decode(out)
}
