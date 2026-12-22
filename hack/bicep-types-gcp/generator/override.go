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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

const overridesDir = "overrides"

// Override is a type's hand-reviewed override file, for what neither the proto nor the Discovery document says. Each
// entry should cite its source in a comment.
type Override struct {
	// ReadOnly, CreateOnly, WriteOnly and Required add JSON Pointers, such as /properties/id, to the generated sets.
	ReadOnly   []string `yaml:"readOnly"`
	CreateOnly []string `yaml:"createOnly"`
	WriteOnly  []string `yaml:"writeOnly"`
	Required   []string `yaml:"required"`

	// Unordered lists arrays whose order GCP doesn't keep. Each gets "insertionOrder": false.
	Unordered []string `yaml:"unordered"`

	// PropertyTransform maps a JSON Pointer to an expression that turns the template's value into the form GCP
	// returns, such as $uppercase(location). A transform on an array's items, such as /properties/dataLocations/*, reads
	// the item by the array's name, such as $uppercase(dataLocations).
	PropertyTransform map[string]string `yaml:"propertyTransform"`

	// Metadata sets the type's metadata.
	Metadata struct {
		IdentityScope schema.IdentityScope `yaml:"identityScope"`
		OnDelete      schema.OnDelete      `yaml:"onDelete"`
	} `yaml:"metadata"`

	// WaitAfterCreate is how long after a create a read may still miss the resource, such as 60s.
	WaitAfterCreate string `yaml:"waitAfterCreate"`

	// Description replaces the type's description from the Discovery document.
	Description string `yaml:"description"`

	// DiscoveryCollection picks the Discovery collection, such as projects.topics, when several return the type.
	DiscoveryCollection string `yaml:"discoveryCollection"`
}

// readOverride reads a type's override file. A type without one gets an empty override.
func readOverride(root string, t CatalogType) (*Override, error) {
	override := &Override{}
	data, err := os.ReadFile(filepath.Join(root, overridesDir, t.OverrideFile()))
	if errors.Is(err, fs.ErrNotExist) {
		return override, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeStrict(data, override); err != nil {
		return nil, fmt.Errorf("the override %s is not valid: %w", t.OverrideFile(), err)
	}
	switch override.Metadata.IdentityScope {
	case schema.IdentityScopeFull, schema.IdentityScopeProject:
	default:
		return nil, fmt.Errorf("the override %s has the unknown identityScope %q", t.OverrideFile(), override.Metadata.IdentityScope)
	}
	switch override.Metadata.OnDelete {
	case "", schema.OnDeleteDelete, schema.OnDeleteReset, schema.OnDeleteNothing, schema.OnDeleteReject, schema.OnDeleteLeave:
	default:
		return nil, fmt.Errorf("the override %s has the unknown onDelete %q", t.OverrideFile(), override.Metadata.OnDelete)
	}
	if override.WaitAfterCreate != "" {
		if _, err := time.ParseDuration(override.WaitAfterCreate); err != nil {
			return nil, fmt.Errorf("the override %s has a waitAfterCreate that isn't a duration: %w", t.OverrideFile(), err)
		}
	}
	return override, nil
}
