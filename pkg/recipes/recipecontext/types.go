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

package recipecontext

import (
	"github.com/radius-project/radius/pkg/recipes"
)

const (
	// RecipeContextParamKey represents the key for the recipe context object parameter.
	RecipeContextParamKey = "context"
)

// Context represents the context information which accesses portable resource properties. Recipe template authors
// can leverage the RecipeContext parameter to access portable resource properties to generate name and properties
// that are unique for the portable resource calling the recipe.
type Context struct {
	// Resource represents the resource information of the deploying recipe resource.
	Resource Resource `json:"resource"`
	// Application represents environment resource information.
	Application ResourceInfo `json:"application"`
	// Environment represents environment resource information.
	Environment ResourceInfo `json:"environment"`
	// Runtime represents Kubernetes Runtime configuration.
	Runtime recipes.RuntimeConfiguration `json:"runtime"`
	// Azure represents Azure provider scope.
	Azure *ProviderAzure `json:"azure,omitempty"`
	// AWS represents AWS provider scope.
	AWS *ProviderAWS `json:"aws,omitempty"`
	// Clouds holds the scope of each cloud in the environment's providers.clouds, keyed by cloud name. Each
	// cloud's map has "scope", the full UCP scope, and one key per scope segment after the plane: the segment
	// type in singular form, mapped to its value. For example, the scope
	// /planes/gcp/gcp/projects/p1/locations/us-central1 gives {"scope": "<the scope>", "project": "p1",
	// "location": "us-central1"}, which a recipe reads as context.clouds.gcp.project.
	Clouds map[string]map[string]string `json:"clouds,omitempty"`
}

// Resource contains the information needed to deploy a recipe.
// In the case the resource is a portable resource, it represents the resource's id, name and type.
type Resource struct {
	// ResourceInfo represents name and id of the resource
	ResourceInfo
	// Type represents the resource type, this will be a namespace/type combo. Ex. Applications.Core/Environment
	Type string `json:"type"`

	// Properties represents the properties of the resource.
	Properties map[string]any `json:"properties,omitempty"`

	// Connections represent a map of connections to other resources.
	// The key is the connection name, and the value contains the connected resource's metadata and properties.
	// We enrich the recipe context with this, allowing the recipe to access connected resource info using:
	// context.resource.connections.[connection-name].properties.[property-name]
	// context.resource.connections.[connection-name].secrets.[secret-name].source
	// context.resource.connections.[connection-name].secrets.[secret-name].key
	// context.resource.connections.[connection-name].id
	// context.resource.connections.[connection-name].name
	// context.resource.connections.[connection-name].type
	Connections map[string]recipes.ConnectedResource `json:"connections,omitempty"`
}

// ResourceInfo represents name and id of the resource
type ResourceInfo struct {
	// Name represents the resource name.
	Name string `json:"name"`
	// ID represents fully qualified resource id.
	ID string `json:"id"`
}

// ProviderAzure contains Azure provider scope for recipe context.
type ProviderAzure struct {
	// ResourceGroup represents the resource group information.
	ResourceGroup AzureResourceGroup `json:"resourceGroup"`
	// Subscription represents the subscription information.
	Subscription AzureSubscription `json:"subscription"`
	// ResourceNameHash is a short, stable hash used to generate globally unique
	// resource names. It is derived from the lowercased Azure provider scope, application ID,
	// environment ID, and resource ID. A resource deployed without an application contributes
	// an empty application segment, which is a distinct seed rather than a collision with any
	// named application. Because the owner is part of the seed, the hash changes if the
	// resource's application or environment changes.
	ResourceNameHash string `json:"resourceNameHash,omitempty"`
}

// AzureResourceGroup contains Azure Resource Group provider information.
type AzureResourceGroup struct {
	// Name represents the resource name.
	Name string `json:"name"`
	// ID represents fully qualified resource group name.
	ID string `json:"id"`
}

// AzureSubscription contains Azure Subscription provider information.
type AzureSubscription struct {
	// SubscriptionID represents the id of subscription.
	SubscriptionID string `json:"subscriptionId"`
	// ID represents fully qualified subscription id.
	ID string `json:"id"`
}

// ProviderAWS contains AWS Account provider scope for recipe context.
type ProviderAWS struct {
	// Region represents the region of the AWS account.
	Region string `json:"region"`
	// Account represents the account id of the AWS account.
	Account string `json:"account"`
	// ResourceNameHash is a short, stable hash for building unique AWS aliases and names. It is derived from the
	// lowercased AWS account and region, application ID, environment ID, and resource ID, like the Azure hash.
	// Without it, two applications that reuse a resource name in one account and region would build the same alias
	// and point at the same AWS resource. A resource deployed without an application contributes an empty
	// application segment. It is empty when the AWS scope has no account.
	ResourceNameHash string `json:"resourceNameHash,omitempty"`
}
