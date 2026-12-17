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

package recipes

import (
	"bytes"
	"encoding/json"

	"github.com/radius-project/radius/pkg/corerp/datamodel"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
)

// ConnectedResource represents a connected resource's metadata and properties
type ConnectedResource struct {
	// ID represents the fully qualified resource id
	ID string `json:"id"`
	// Name represents the resource name
	Name string `json:"name"`
	// Type represents the resource type
	Type string `json:"type"`
	// Properties represents the resource properties
	Properties map[string]any `json:"properties,omitempty"`
	// Secrets represents non-sensitive references to managed secret keys.
	Secrets map[string]rpv1.ManagedSecretReference `json:"secrets,omitempty"`
}

// Configuration represents runtime and cloud provider configuration, which is used by the driver while deploying recipes.
type Configuration struct {
	// TerraformBackend selects remote state storage; nil uses Kubernetes.
	TerraformBackend *datamodel.TerraformBackend
	// Kubernetes Runtime configuration for the environment.
	Runtime RuntimeConfiguration
	// Cloud providers configuration for the environment
	Providers datamodel.Providers
	// Simulated represents whether the environment is simulated or not.
	Simulated bool

	RecipeConfig datamodel.RecipeConfigProperties
}

// RuntimeConfiguration represents Runtime configuration for the environment.
type RuntimeConfiguration struct {
	Kubernetes *KubernetesRuntime `json:"kubernetes,omitempty"`
}

// KubernetesRuntime represents application and environment namespaces.
type KubernetesRuntime struct {
	// Namespace is set to the application namespace when the portable resource is application-scoped, and set to the environment namespace when it is environment scoped
	Namespace string `json:"namespace"`
	// EnvironmentNamespace is set to environment namespace.
	EnvironmentNamespace string `json:"environmentNamespace"`
}

// EnvironmentDefinition represents the recipe configuration details.
type EnvironmentDefinition struct {
	// Name represents the name of the recipe within the environment
	Name string
	// Driver represents the kind of infrastructure language used to define recipe.
	Driver string
	// ResourceType represents the type of the portable resource this recipe can be consumed by.
	ResourceType string
	// Parameters represents key/value pairs to pass into the recipe template for every resource using this recipe. Specified during recipe registration to environment. Can be overridden by the radius resource consuming this recipe.
	Parameters map[string]any
	// TemplatePath represents path to the template provided by the recipe.
	TemplatePath string
	// TemplateVersion represents the version of the terraform module provided by the recipe.
	TemplateVersion string
	// Allows insecure connections to registry without SSL check.
	PlainHTTP bool
	// Outputs maps resource property names to module output names for direct module support.
	// When nil or empty, all module outputs pass through with their original names.
	Outputs map[string]string
	// SecretOutputs maps secret resource property names to module output names for direct module
	// support. Unlike Outputs, a SecretOutputs entry always routes its module output to the recipe's
	// secret outputs regardless of how the module itself classified it.
	SecretOutputs map[string]string

	// DelegatesTo names the resource type whose instance owns provisioning.
	DelegatesTo string
	// AcceptsDelegationFrom lists resource types accepted by this recipe.
	AcceptsDelegationFrom []string
	// DelegateWhen selects a delegated definition before resolving the target.
	DelegateWhen *datamodel.DelegationCondition
}

// ResourceMetadata represents recipe details provided while deploying a portable or a user-defined resource.
type ResourceMetadata struct {
	// ExecutionID optionally names a persisted native operation; empty retains ordinary driver behavior.
	ExecutionID string
	// RecoverExecution permits observing that operation, never submitting a replacement.
	RecoverExecution bool
	// Name represents the name of the recipe within the environment
	Name string
	// ApplicationID represents fully qualified resource ID for the application that the portable resource is consumed by
	ApplicationID string
	// EnvironmentID represents fully qualified resource ID for the environment that the portable resource is linked to
	EnvironmentID string
	// ResourceID represents fully qualified resource ID for the resource the recipe is deploying
	ResourceID string
	// Properties represents the properties of the resource that the recipe is deploying
	Properties map[string]any
	// ConnectedResourcesProperties represents the connected resources that the recipe is deploying.
	// The key is connection name and the value contains the connected resource's metadata and properties.
	// These are passed into the recipe context.
	ConnectedResourcesProperties map[string]ConnectedResource
	// IncomingReferences contains desired delegate inputs; nil retains ordinary recipe behavior.
	IncomingReferences []IncomingReference
	// Parameters represents key/value pairs to pass into the recipe template. Overrides any parameters set by the environment.
	Parameters map[string]any
}

const (
	TemplateKindBicep     = "bicep"
	TemplateKindTerraform = "terraform"

	// Recipe outputs are expected to be wrapped under an object named "result"
	ResultPropertyName = "result"
)

var (
	SupportedTemplateKind = []string{TemplateKindBicep, TemplateKindTerraform}
)

// RecipeOutput represents recipe deployment output.
type RecipeOutput struct {
	// PendingDeploymentID identifies a Bicep deployment whose cleanup inventory could not be read.
	// It is driver bookkeeping, not a template output.
	PendingDeploymentID string `json:"-"`

	// ResolvedPendingDeployments lists earlier pending deployments that no longer need to block deletion.
	// It is driver bookkeeping, not a template output.
	ResolvedPendingDeployments []string `json:"-"`

	// Resources represents the list of output resources deployed recipe.
	Resources []string

	// ProviderResourceIDs maps output resource IDs in Resources to provider-native IDs, such as AWS ARNs.
	// Recipe drivers set it when they can determine the provider-native ID. Recipe outputs can't set it.
	// Use SetProviderResourceID and ProviderResourceID to access it.
	ProviderResourceIDs map[string]string `json:"-"`

	// UndeletedResources lists the resource IDs from the previous deployment that the driver tried and failed to
	// delete after this deployment, so the caller keeps tracking them. Drivers set it with a
	// RecipeGarbageCollectionFailed error. Recipe outputs can't set it.
	UndeletedResources []string `json:"-"`

	// Secrets represents the key/value pairs of secret values of the deployed resource.
	Secrets map[string]any

	// Values represents the key/value pairs of properties of the deployed resource.
	Values map[string]any

	// DelegatedOutputs contains logical delegate values, never platform inventory.
	DelegatedOutputs []DelegatedOutput `json:"delegatedOutputs,omitempty"`

	// Status represents the recipe status at deployment time of resource.
	Status *rpv1.RecipeStatus
}

// SecretData represents secrets data and includes secret type and a map of secret keys to their values.
type SecretData struct {
	Type string            `json:"type"`
	Data map[string]string `json:"data"`
}

// RecipePackResource represents a recipe pack resource with its recipes.
type RecipePackResource struct {
	// ID represents the fully qualified resource ID of the recipe pack
	ID string
	// Name represents the name of the recipe pack
	Name string
	// Description represents the description of the recipe pack
	Description string
	// Recipes represents the recipes available in this recipe pack
	Recipes map[string]RecipeDefinition
}

// RecipeDefinition represents a recipe definition for a specific resource type in a recipe pack.
type RecipeDefinition struct {
	// Kind represents the type of recipe (e.g., terraform, bicep)
	Kind string
	// Source represents URL or path to the recipe source
	Source string
	// Parameters represents parameters to pass to the recipe
	Parameters map[string]any
	// Outputs maps resource property names to module output names for direct module support.
	// When nil or empty, all module outputs pass through with their original names.
	Outputs map[string]string
	// SecretOutputs maps secret resource property names to module output names for direct module
	// support. A SecretOutputs entry always routes its module output to the recipe's secret outputs.
	SecretOutputs map[string]string
	// PlainHTTP connects to the source using HTTP (not-HTTPS)
	PlainHTTP bool

	// DelegatesTo names the resource type whose instance owns provisioning.
	DelegatesTo string
	// AcceptsDelegationFrom lists resource types accepted by this recipe.
	AcceptsDelegationFrom []string
	// DelegateWhen selects a delegated definition before resolving the target.
	DelegateWhen *datamodel.DelegationCondition
}

// PrepareRecipeOutput populates the recipe output from the recipe deployment output stored in the "result" object.
// outputs map is the value of "result" output from the recipe deployment response.
func (ro *RecipeOutput) PrepareRecipeResponse(resultValue map[string]any) error {
	b, err := json.Marshal(&resultValue)
	if err != nil {
		return err
	}

	// Using a decoder to block unknown fields.
	decoder := json.NewDecoder(bytes.NewBuffer(b))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(ro)
	if err != nil {
		return err
	}

	// Make sure maps are non-nil (it's just friendly).
	if ro.Secrets == nil {
		ro.Secrets = map[string]any{}
	}
	if ro.Values == nil {
		ro.Values = map[string]any{}
	}
	if ro.Resources == nil {
		ro.Resources = []string{}
	}

	return nil
}

// SetProviderResourceID records the provider-native ID, such as an AWS ARN, of the output resource with the given ID.
func (ro *RecipeOutput) SetProviderResourceID(id string, providerResourceID string) {
	if ro.ProviderResourceIDs == nil {
		ro.ProviderResourceIDs = map[string]string{}
	}
	ro.ProviderResourceIDs[id] = providerResourceID
}

// ProviderResourceID returns the provider-native ID of the output resource with the given ID, or an empty string
// when the driver could not determine it. IDs must match exactly: AWS resource names are case-sensitive, so IDs that
// differ only by case can be different resources.
func (ro *RecipeOutput) ProviderResourceID(id string) string {
	return ro.ProviderResourceIDs[id]
}
