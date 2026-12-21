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

package v20250801preview

import (
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/to"
	gcpresource "github.com/radius-project/radius/pkg/ucp/resources/gcp"
)

// ConvertTo converts from the versioned Environment resource to version-agnostic datamodel.
func (src *EnvironmentResource) ConvertTo() (v1.DataModelInterface, error) {
	// Note: SystemData conversion isn't required since this property comes ARM and datastore.
	converted := &datamodel.Environment_v20250801preview{
		ID:                     to.String(src.ID),
		Name:                   to.String(src.Name),
		Type:                   to.String(src.Type),
		Location:               to.String(src.Location),
		Tags:                   to.StringMap(src.Tags),
		CreatedAPIVersion:      Version,
		UpdatedAPIVersion:      Version,
		AsyncProvisioningState: toProvisioningStateDataModel(src.Properties.ProvisioningState),
		Properties:             datamodel.EnvironmentProperties_v20250801preview{},
	}

	// Convert RecipePacks
	if src.Properties.RecipePacks != nil {
		converted.Properties.RecipePacks = to.StringArray(src.Properties.RecipePacks)
	}

	// Convert RecipeParameters
	if src.Properties.RecipeParameters != nil {
		converted.Properties.RecipeParameters = map[string]map[string]any{}
		for k, v := range src.Properties.RecipeParameters {
			if v != nil {
				converted.Properties.RecipeParameters[k] = v.AdditionalProperties
			}
		}
	}

	// Convert Providers
	if src.Properties.Providers != nil {
		if gcp := src.Properties.Providers.Gcp; gcp != nil {
			if _, err := gcpresource.Scope(to.String(gcp.Project), to.String(gcp.Location)); err != nil {
				return nil, v1.NewClientErrInvalidRequest(err.Error())
			}
		}
		converted.Properties.Providers = toProvidersDataModel(src.Properties.Providers)
	}

	// Convert Simulated
	if src.Properties.Simulated != nil && *src.Properties.Simulated {
		converted.Properties.Simulated = true
	}

	// Convert TerraformSettings
	if src.Properties.TerraformSettings != nil {
		converted.Properties.TerraformSettings = to.String(src.Properties.TerraformSettings)
	}

	// Convert BicepSettings
	if src.Properties.BicepSettings != nil {
		converted.Properties.BicepSettings = to.String(src.Properties.BicepSettings)
	}

	return converted, nil
}

// ConvertFrom converts from version-agnostic datamodel to the versioned Environment resource.
func (dst *EnvironmentResource) ConvertFrom(src v1.DataModelInterface) error {
	env, ok := src.(*datamodel.Environment_v20250801preview)
	if !ok {
		return v1.ErrInvalidModelConversion
	}

	dst.ID = new(env.ID)
	dst.Name = new(env.Name)
	dst.Type = new(env.Type)
	dst.SystemData = fromSystemDataModel(&env.SystemData)
	dst.Location = new(env.Location)
	dst.Tags = *to.StringMapPtr(env.Tags)
	dst.Properties = &EnvironmentProperties{
		ProvisioningState: fromProvisioningStateDataModel(env.InternalMetadata.AsyncProvisioningState),
	}

	// Convert RecipePacks
	if len(env.Properties.RecipePacks) > 0 {
		dst.Properties.RecipePacks = to.ArrayofStringPtrs(env.Properties.RecipePacks)
	}

	// Convert RecipeParameters
	if len(env.Properties.RecipeParameters) > 0 {
		dst.Properties.RecipeParameters = map[string]*RecipeParameterValue{}
		for k, v := range env.Properties.RecipeParameters {
			dst.Properties.RecipeParameters[k] = &RecipeParameterValue{AdditionalProperties: v}
		}
	}

	// Convert Providers
	if env.Properties.Providers != nil {
		dst.Properties.Providers = fromProvidersDataModel(env.Properties.Providers)
	}

	// Convert Simulated
	if env.Properties.Simulated {
		dst.Properties.Simulated = new(env.Properties.Simulated)
	}

	// Convert TerraformSettings
	if env.Properties.TerraformSettings != "" {
		dst.Properties.TerraformSettings = &env.Properties.TerraformSettings
	}

	// Convert BicepSettings
	if env.Properties.BicepSettings != "" {
		dst.Properties.BicepSettings = &env.Properties.BicepSettings
	}

	return nil
}

func toProvidersDataModel(providers *Providers) *datamodel.Providers_v20250801preview {
	if providers == nil {
		return nil
	}

	result := &datamodel.Providers_v20250801preview{}

	// Convert Azure provider
	if providers.Azure != nil {
		result.Azure = &datamodel.ProvidersAzure_v20250801preview{
			SubscriptionId:    to.String(providers.Azure.SubscriptionID),
			ResourceGroupName: to.String(providers.Azure.ResourceGroupName),
		}

		// Convert Identity
		if providers.Azure.Identity != nil {
			result.Azure.Identity = &rpv1.IdentitySettings{
				Kind:            toIdentityKindDataModel(providers.Azure.Identity.Kind),
				Resource:        to.String(providers.Azure.Identity.Resource),
				OIDCIssuer:      to.String(providers.Azure.Identity.OidcIssuer),
				ManagedIdentity: to.StringArray(providers.Azure.Identity.ManagedIdentity),
			}
		}
	}

	// Convert Kubernetes provider
	if providers.Kubernetes != nil {
		result.Kubernetes = &datamodel.ProvidersKubernetes_v20250801preview{
			Namespace: to.String(providers.Kubernetes.Namespace),
		}
	}

	// Convert AWS provider
	if providers.Aws != nil {
		result.AWS = &datamodel.ProvidersAWS_v20250801preview{
			Region:    to.String(providers.Aws.Region),
			AccountID: to.String(providers.Aws.AccountID),
		}
	}
	if providers.Gcp != nil {
		result.GCP = &datamodel.ProvidersGCP_v20250801preview{
			Project:  to.String(providers.Gcp.Project),
			Location: to.String(providers.Gcp.Location),
		}
	}

	return result
}

func fromProvidersDataModel(providers *datamodel.Providers_v20250801preview) *Providers {
	if providers == nil {
		return nil
	}

	result := &Providers{}

	// Convert Azure provider
	if providers.Azure != nil {
		result.Azure = &ProvidersAzure{
			SubscriptionID:    new(providers.Azure.SubscriptionId),
			ResourceGroupName: new(providers.Azure.ResourceGroupName),
		}

		// Convert Identity
		if providers.Azure.Identity != nil {
			result.Azure.Identity = &IdentitySettings{
				Kind:            fromIdentityKind(providers.Azure.Identity.Kind),
				Resource:        new(providers.Azure.Identity.Resource),
				OidcIssuer:      new(providers.Azure.Identity.OIDCIssuer),
				ManagedIdentity: to.ArrayofStringPtrs(providers.Azure.Identity.ManagedIdentity),
			}
		}
	}

	// Convert Kubernetes provider
	if providers.Kubernetes != nil {
		result.Kubernetes = &ProvidersKubernetes{
			Namespace: new(providers.Kubernetes.Namespace),
		}
	}

	// Convert AWS provider
	if providers.AWS != nil {
		result.Aws = &ProvidersAws{
			Region:    new(providers.AWS.Region),
			AccountID: new(providers.AWS.AccountID),
		}
	}
	if providers.GCP != nil {
		result.Gcp = &ProvidersGcp{
			Project:  new(providers.GCP.Project),
			Location: new(providers.GCP.Location),
		}
	}

	return result
}

func toProvisioningStateDataModel(state *ProvisioningState) v1.ProvisioningState {
	if state == nil {
		return v1.ProvisioningStateSucceeded
	}

	switch *state {
	case ProvisioningStateCreating:
		return v1.ProvisioningStateProvisioning
	case ProvisioningStateUpdating:
		return v1.ProvisioningStateUpdating
	case ProvisioningStateDeleting:
		return v1.ProvisioningStateDeleting
	case ProvisioningStateAccepted:
		return v1.ProvisioningStateAccepted
	case ProvisioningStateProvisioning:
		return v1.ProvisioningStateProvisioning
	case ProvisioningStateSucceeded:
		return v1.ProvisioningStateSucceeded
	case ProvisioningStateFailed:
		return v1.ProvisioningStateFailed
	case ProvisioningStateCanceled:
		return v1.ProvisioningStateCanceled
	default:
		return v1.ProvisioningStateSucceeded
	}
}

func fromProvisioningStateDataModel(state v1.ProvisioningState) *ProvisioningState {
	switch state {
	case v1.ProvisioningStateProvisioning:
		return new(ProvisioningStateProvisioning)
	case v1.ProvisioningStateUpdating:
		return new(ProvisioningStateUpdating)
	case v1.ProvisioningStateDeleting:
		return new(ProvisioningStateDeleting)
	case v1.ProvisioningStateAccepted:
		return new(ProvisioningStateAccepted)
	case v1.ProvisioningStateSucceeded:
		return new(ProvisioningStateSucceeded)
	case v1.ProvisioningStateFailed:
		return new(ProvisioningStateFailed)
	case v1.ProvisioningStateCanceled:
		return new(ProvisioningStateCanceled)
	default:
		return new(ProvisioningStateSucceeded)
	}
}

func toIdentityKindDataModel(kind *IdentitySettingKind) rpv1.IdentitySettingKind {
	if kind == nil {
		return rpv1.IdentityNone
	}

	switch *kind {
	case IdentitySettingKindUndefined:
		return rpv1.IdentityNone
	case IdentitySettingKindAzureComWorkload:
		return rpv1.AzureIdentityWorkload
	case IdentitySettingKindUserAssigned:
		return rpv1.UserAssigned
	case IdentitySettingKindSystemAssigned:
		return rpv1.SystemAssigned
	case IdentitySettingKindSystemAssignedUserAssigned:
		return rpv1.SystemAssignedUserAssigned
	default:
		return rpv1.IdentityNone
	}
}

func fromIdentityKind(kind rpv1.IdentitySettingKind) *IdentitySettingKind {
	switch kind {
	case rpv1.IdentityNone:
		return new(IdentitySettingKindUndefined)
	case rpv1.AzureIdentityWorkload:
		return new(IdentitySettingKindAzureComWorkload)
	case rpv1.UserAssigned:
		return new(IdentitySettingKindUserAssigned)
	case rpv1.SystemAssigned:
		return new(IdentitySettingKindSystemAssigned)
	case rpv1.SystemAssignedUserAssigned:
		return new(IdentitySettingKindSystemAssignedUserAssigned)
	default:
		return new(IdentitySettingKindUndefined)
	}
}

func fromSystemDataModel(systemData *v1.SystemData) *SystemData {
	if systemData == nil {
		return nil
	}

	return &SystemData{
		CreatedBy:          new(systemData.CreatedBy),
		CreatedByType:      (*CreatedByType)(new(systemData.CreatedByType)),
		CreatedAt:          v1.UnmarshalTimeString(systemData.CreatedAt),
		LastModifiedBy:     new(systemData.LastModifiedBy),
		LastModifiedByType: (*CreatedByType)(new(systemData.LastModifiedByType)),
		LastModifiedAt:     v1.UnmarshalTimeString(systemData.LastModifiedAt),
	}
}
