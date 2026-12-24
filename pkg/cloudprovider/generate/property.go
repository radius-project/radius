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

// Package generate is rad cloud generate: it builds a cloud provider's type schemas (pkg/cloudprovider/sdk/rest
// Schema files) and its Bicep extension from the OpenAPI documents and overrides the manifest names. It generalizes
// the GCP generator (hack/bicep-types-gcp) from Google's Discovery documents to OpenAPI.
//
// The generator proposes; a contributor reviews. What OpenAPI can't say, such as which properties the cloud sets
// itself when the document doesn't mark them readOnly, goes in an overrides file next to the manifest.
package generate

// Property is a JSON Schema of one property, with the keywords the schema files and the Bicep types use.
type Property struct {
	Ref                  string               `json:"$ref,omitempty"`
	Type                 string               `json:"type,omitempty"`
	Format               string               `json:"format,omitempty"`
	Description          string               `json:"description,omitempty"`
	Enum                 []string             `json:"enum,omitempty"`
	Pattern              string               `json:"pattern,omitempty"`
	Properties           map[string]*Property `json:"properties,omitempty"`
	AdditionalProperties *Property            `json:"additionalProperties,omitempty"`
	Items                *Property            `json:"items,omitempty"`
	Required             []string             `json:"required,omitempty"`
}

// Resource is what the Bicep types are built from: one type's properties and the pointers that flag them.
type Resource struct {
	TypeName            string
	Properties          map[string]*Property
	Definitions         map[string]*Property
	Required            []string
	PrimaryIdentifier   []string
	ReadOnlyProperties  []string
	WriteOnlyProperties []string
}
