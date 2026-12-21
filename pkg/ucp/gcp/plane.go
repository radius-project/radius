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

package gcp

import (
	"sort"

	"github.com/radius-project/radius/pkg/gcp/schemas"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// ScopeSegments are the scope segments of the GCP plane after /planes/gcp/{planeName}.
var ScopeSegments = []string{"projects", "locations"}

// hooks are the per-type hooks. The types Radius ships need none yet.
var hooks = map[string]Hooks{}

// NewPlane returns the GCP plane for UCP's core: a handler for every built-in GCP schema, calling Google APIs with
// client. fingerprintKey returns the key for fingerprints of write-only values.
func NewPlane(client *Client, fingerprintKey func() (*cloudresource.FingerprintKey, error)) (*cloudresource.Plane, error) {
	all, err := schemas.Load()
	if err != nil {
		return nil, err
	}
	return NewPlaneFromSchemas(all, client, fingerprintKey)
}

// NewPlaneFromSchemas is NewPlane with the schemas given, for tests.
func NewPlaneFromSchemas(all map[string]*schemas.Schema, client *Client, fingerprintKey func() (*cloudresource.FingerprintKey, error)) (*cloudresource.Plane, error) {
	names := []string{}
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	types := []*cloudresource.Type{}
	for _, name := range names {
		s := all[name]
		types = append(types, &cloudresource.Type{Schema: &s.Schema, Handler: NewHandler(s, client, hooks[name])})
	}
	registry, err := cloudresource.NewRegistry(types...)
	if err != nil {
		return nil, err
	}
	return &cloudresource.Plane{
		Type:           "gcp",
		DisplayName:    "GCP",
		ScopeSegments:  ScopeSegments,
		Registry:       registry,
		FingerprintKey: fingerprintKey,
	}, nil
}
