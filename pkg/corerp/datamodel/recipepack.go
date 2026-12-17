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

package datamodel

import (
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
)

const RecipePackResourceType = "Radius.Core/recipePacks"

// RecipeKindDelegated contributes desired inputs to another resource's provisioning recipe.
const RecipeKindDelegated = "delegated"

// RecipePack represents the 2025-08-01-preview recipe pack resource.
type RecipePack struct {
	v1.BaseResource

	// Properties is the properties of the resource.
	Properties RecipePackProperties `json:"properties"`
}

// ResourceTypeName returns the resource type of the RecipePack instance.
func (r *RecipePack) ResourceTypeName() string {
	return RecipePackResourceType
}

// RecipePackProperties represents the properties of the recipe pack resource.
type RecipePackProperties struct {
	// Recipes is a map of resource types to their recipe configurations.
	Recipes map[string]*RecipeDefinition `json:"recipes"`

	// Description of what this recipe pack provides.
	Description string `json:"description,omitempty"`

	// ReferencedBy is a list of environment IDs that reference this recipe pack.
	ReferencedBy []string `json:"referencedBy,omitempty"`
}

// DelegationCondition selects instances by one top-level resource input.
type DelegationCondition struct {
	Property    string `json:"property"`
	Equals      string `json:"equals"`
	DelegatesTo string `json:"delegatesTo"`
}

// RecipeDefinition represents a recipe definition in the datamodel.
type RecipeDefinition struct {
	// Kind is the type of recipe (e.g., terraform, bicep).
	Kind string `json:"kind"`

	// Source is the URL or path to the recipe source.
	Source string `json:"source,omitempty"`

	// Parameters to pass to the recipe.
	Parameters map[string]any `json:"parameters,omitempty"`

	// Outputs maps resource-type property names to module output names. Used for recipes that point
	// directly at a Bicep or Terraform module to map the module's outputs onto resource properties.
	Outputs map[string]string `json:"outputs,omitempty"`

	// SecretOutputs maps secret resource-type property names to module output names. Unlike Outputs, a
	// SecretOutputs entry always routes its module output to the resource's secret outputs.
	SecretOutputs map[string]string `json:"secretOutputs,omitempty"`

	// PlainHTTP connects to the source using HTTP (not-HTTPS).
	PlainHTTP bool `json:"plainHTTP,omitempty"`

	// DelegatesTo names the target Radius resource type, not an instance or property path.
	DelegatesTo string `json:"delegatesTo,omitempty"`

	// AcceptsDelegationFrom lists resource types accepted by this provisioning recipe.
	AcceptsDelegationFrom []string `json:"acceptsDelegationFrom,omitempty"`

	// DelegateWhen replaces this provisioning definition only for matching inputs.
	DelegateWhen *DelegationCondition `json:"delegateWhen,omitempty"`
}
