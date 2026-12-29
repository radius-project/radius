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
	"fmt"
	"strings"

	coredm "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/hashutil"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
	resources_azure "github.com/radius-project/radius/pkg/ucp/resources/azure"
)

var (
	ErrParseFormat = "failed to parse %s: %q while building the recipe context parameter %w"
)

// resourceNameHashLength keeps 16 hex chars (64 bits): short names, negligible collision risk.
const resourceNameHashLength = 16

// New creates the context parameter for the recipe with the portable resource, environment, and application info
func New(metadata *recipes.ResourceMetadata, config *recipes.Configuration) (*Context, error) {
	parsedResource, err := resources.ParseResource(metadata.ResourceID)
	if err != nil {
		return nil, fmt.Errorf(ErrParseFormat, "resourceID", metadata.ResourceID, err)
	}

	parsedEnv, err := resources.ParseResource(metadata.EnvironmentID)
	if err != nil {
		return nil, fmt.Errorf(ErrParseFormat, "environmentID", metadata.EnvironmentID, err)
	}

	recipeContext := Context{
		Resource: Resource{
			ResourceInfo: ResourceInfo{
				Name: parsedResource.Name(),
				ID:   metadata.ResourceID,
			},
			Type:       parsedResource.Type(),
			Properties: metadata.Properties,
		},
		Environment: ResourceInfo{
			Name: parsedEnv.Name(),
			ID:   metadata.EnvironmentID,
		},
	}

	if config.Runtime.Kubernetes != nil {
		recipeContext.Runtime.Kubernetes = &recipes.KubernetesRuntime{
			Namespace:            config.Runtime.Kubernetes.Namespace,
			EnvironmentNamespace: config.Runtime.Kubernetes.EnvironmentNamespace,
		}
	}

	if metadata.ApplicationID != "" {
		parsedApp, err := resources.ParseResource(metadata.ApplicationID)
		if err != nil {
			return nil, fmt.Errorf(ErrParseFormat, "applicationID", metadata.ApplicationID, err)
		}
		recipeContext.Application.ID = metadata.ApplicationID
		recipeContext.Application.Name = parsedApp.Name()
		if config.Runtime.Kubernetes != nil {
			recipeContext.Runtime.Kubernetes.Namespace = config.Runtime.Kubernetes.Namespace
		}
	}

	providers := config.Providers

	if providers.Azure != (coredm.ProvidersAzure{}) {
		p, err := resources.ParseScope(providers.Azure.Scope)
		if err != nil {
			return nil, fmt.Errorf(ErrParseFormat, "Azure scope", providers.Azure.Scope, err)
		}

		subID := p.FindScope(resources_azure.ScopeSubscriptions)
		rgName := p.FindScope(resources_azure.ScopeResourceGroups)
		recipeContext.Azure = &ProviderAzure{
			ResourceGroup: AzureResourceGroup{
				Name: rgName,
				ID:   "/subscriptions/" + subID + "/resourceGroups/" + rgName,
			},
			Subscription: AzureSubscription{
				SubscriptionID: subID,
				ID:             "/subscriptions/" + subID,
			},
		}

		azureScopeID := recipeContext.Azure.Subscription.ID
		if rgName != "" {
			azureScopeID = recipeContext.Azure.ResourceGroup.ID
		}

		// Use the configured Azure scope so subscription-scoped recipes also receive a stable hash.
		if subID != "" && recipeContext.Resource.ID != "" {
			// The application and environment are part of the seed because the
			// resource ID is scoped to a UCP resource group and names the resource,
			// not its owner. Without them, two applications that reuse a resource
			// name in one Azure scope resolve to the same cloud resource.
			seed := strings.ToLower(azureScopeID) + "\x00" +
				strings.ToLower(recipeContext.Application.ID) + "\x00" +
				strings.ToLower(recipeContext.Environment.ID) + "\x00" +
				strings.ToLower(recipeContext.Resource.ID)
			recipeContext.Azure.ResourceNameHash = hashutil.Hex([]byte(seed))[:resourceNameHashLength]
		}
	}

	if providers.AWS != (coredm.ProvidersAWS{}) {
		p, err := resources.ParseScope(providers.AWS.Scope)
		if err != nil {
			return nil, fmt.Errorf(ErrParseFormat, "AWS scope", providers.AWS.Scope, err)
		}
		recipeContext.AWS = &ProviderAWS{
			Region:  p.FindScope(resources_aws.ScopeRegions),
			Account: p.FindScope(resources_aws.ScopeAccounts),
		}

		if recipeContext.AWS.Account != "" && recipeContext.Resource.ID != "" {
			// Same seed shape as the Azure hash: the scope, then the owner of the resource.
			seed := strings.ToLower(recipeContext.AWS.Account) + "\x00" +
				strings.ToLower(recipeContext.AWS.Region) + "\x00" +
				strings.ToLower(recipeContext.Application.ID) + "\x00" +
				strings.ToLower(recipeContext.Environment.ID) + "\x00" +
				strings.ToLower(recipeContext.Resource.ID)
			recipeContext.AWS.ResourceNameHash = hashutil.Hex([]byte(seed))[:resourceNameHashLength]
		}
	}

	for name, cloud := range providers.Clouds {
		if cloud.Scope == "" {
			continue
		}
		values, err := cloudScopeValues(cloud.Scope)
		if err != nil {
			return nil, fmt.Errorf(ErrParseFormat, name+" scope", cloud.Scope, err)
		}
		if recipeContext.Clouds == nil {
			recipeContext.Clouds = map[string]map[string]string{}
		}
		recipeContext.Clouds[name] = values
	}

	return &recipeContext, nil
}

// cloudScopeValues returns a cloud's scope and, for each scope segment after the plane, the segment type in
// singular form mapped to its value.
func cloudScopeValues(scope string) (map[string]string, error) {
	p, err := resources.ParseScope(scope)
	if err != nil {
		return nil, err
	}
	segments := p.ScopeSegments()
	if len(segments) == 0 {
		return nil, fmt.Errorf("scope has no plane")
	}
	values := map[string]string{}
	for _, segment := range segments[1:] {
		values[singular(segment.Type)] = segment.Name
	}
	values["scope"] = scope
	return values, nil
}

// singular returns the singular form of a scope segment type, such as project for projects.
func singular(segmentType string) string {
	switch {
	case strings.HasSuffix(segmentType, "ies"):
		return strings.TrimSuffix(segmentType, "ies") + "y"
	case strings.HasSuffix(segmentType, "s"):
		return strings.TrimSuffix(segmentType, "s")
	}
	return segmentType
}
