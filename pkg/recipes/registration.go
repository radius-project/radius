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

package recipes

import (
	"fmt"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/schema"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// ValidateRecipeDefinition validates delegation metadata without choosing a target instance.
func ValidateRecipeDefinition(resourceType string, definition *datamodel.RecipeDefinition) error {
	if definition == nil {
		return fmt.Errorf("recipe for resource type %q is missing its definition", resourceType)
	}
	if definition.Kind == datamodel.RecipeKindDelegated {
		if definition.DelegateWhen != nil {
			return fmt.Errorf("a delegated recipe cannot specify delegateWhen")
		}
		if definition.Source != "" || definition.Parameters != nil || definition.Outputs != nil || definition.SecretOutputs != nil || definition.PlainHTTP {
			return fmt.Errorf("delegated recipe for resource type %q cannot specify provisioning fields", resourceType)
		}
		if len(definition.AcceptsDelegationFrom) != 0 {
			return fmt.Errorf("delegated recipe cannot accept delegation")
		}
		if err := validateDelegationResourceType(resourceType); err != nil {
			return err
		}
		if definition.DelegatesTo == "" {
			return fmt.Errorf("delegated recipe requires delegatesTo")
		}
		if err := validateDelegationResourceType(definition.DelegatesTo); err != nil {
			return err
		}
		if strings.EqualFold(resourceType, definition.DelegatesTo) {
			return fmt.Errorf("a resource type cannot delegate provisioning to itself")
		}
	} else {
		if definition.Kind != TemplateKindBicep && definition.Kind != TemplateKindTerraform {
			return fmt.Errorf("recipe requires kind bicep, terraform, or delegated")
		}
		if strings.TrimSpace(definition.Source) == "" {
			return fmt.Errorf("a provisioning recipe requires a source")
		}
		if definition.DelegatesTo != "" {
			return fmt.Errorf("only a delegated recipe can specify delegatesTo")
		}
		if condition := definition.DelegateWhen; condition != nil {
			if len(definition.AcceptsDelegationFrom) != 0 {
				return fmt.Errorf("a conditional delegate cannot accept delegation")
			}
			if strings.TrimSpace(condition.Property) == "" || strings.ContainsAny(condition.Property, ".[]/\\") || strings.TrimSpace(condition.Equals) == "" {
				return fmt.Errorf("delegateWhen requires a top-level property and a nonempty literal equals value")
			}
			if err := validateDelegationResourceType(condition.DelegatesTo); err != nil {
				return fmt.Errorf("invalid delegateWhen target: %w", err)
			}
			if strings.EqualFold(resourceType, condition.DelegatesTo) {
				return fmt.Errorf("a resource type cannot delegate provisioning to itself")
			}
		}
	}
	seen := make(map[string]struct{}, len(definition.AcceptsDelegationFrom))
	for _, accepted := range definition.AcceptsDelegationFrom {
		if err := validateDelegationResourceType(accepted); err != nil {
			return fmt.Errorf("invalid acceptsDelegationFrom entry: %w", err)
		}
		key := strings.ToLower(accepted)
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate accepted resource type %q", accepted)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// ValidateRecipePack checks consent in the same pack for conditional delegation.
func ValidateRecipePack(definitions map[string]*datamodel.RecipeDefinition) error {
	byType := make(map[string]*datamodel.RecipeDefinition, len(definitions))
	for resourceType, definition := range definitions {
		if err := ValidateRecipeDefinition(resourceType, definition); err != nil {
			return err
		}
		key := strings.ToLower(resourceType)
		if byType[key] != nil {
			return fmt.Errorf("duplicate recipe for resource type %q", resourceType)
		}
		byType[key] = definition
	}
	for resourceType, definition := range definitions {
		if condition := definition.DelegateWhen; condition != nil {
			target := byType[strings.ToLower(condition.DelegatesTo)]
			if target == nil || !slices.ContainsFunc(target.AcceptsDelegationFrom, func(t string) bool {
				return strings.EqualFold(t, resourceType)
			}) {
				return fmt.Errorf("delegateWhen for %q requires target consent in the same recipe pack", resourceType)
			}
		}
	}
	return nil
}

// SelectForResource resolves a registration before inspecting any target references.
// Never mutate the shared registration or copy the ordinary driver's settings to a delegate.
func (d *EnvironmentDefinition) SelectForResource(properties, resourceSchema map[string]any) (*EnvironmentDefinition, error) {
	c := d.DelegateWhen
	if c == nil {
		return d, nil
	}
	fields, _ := resourceSchema["properties"].(map[string]any)
	field, _ := fields[c.Property].(map[string]any)
	if field["type"] != "string" || field["readOnly"] == true || field["x-radius-sensitive"] == true {
		return nil, fmt.Errorf("delegateWhen property %q must be a writable, non-sensitive string in the resource schema", c.Property)
	}
	value, supplied := properties[c.Property]
	if !supplied {
		defaults := map[string]any{}
		schema.ApplyDefaults(defaults, resourceSchema)
		value, supplied = defaults[c.Property]
		if !supplied {
			return d, nil
		}
	}
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("delegateWhen property %q must be a string", c.Property)
	}
	if text != c.Equals {
		return d, nil
	}
	return &EnvironmentDefinition{
		Driver: datamodel.RecipeKindDelegated, DelegatesTo: c.DelegatesTo, ResourceType: d.ResourceType, Name: d.Name,
		DelegateWhen: c,
	}, nil
}

func validateDelegationResourceType(resourceType string) error {
	id, err := resources.ParseResource("/planes/radius/local/resourceGroups/validation/providers/" + resourceType + "/validation")
	if err != nil || id.Type() != resourceType {
		return fmt.Errorf("%q is not a fully qualified resource type", resourceType)
	}
	return nil
}

// SelectDelegationTarget resolves exactly one distinct annotated reference of the registered type.
// The caller validates target consent, scope, and lifecycle bindings.
func SelectDelegationTarget(properties, sourceSchema map[string]any, targetType string) (resources.ID, error) {
	if err := validateDelegationResourceType(targetType); err != nil {
		return resources.ID{}, err
	}
	references, err := schema.ExtractResourceReferences(properties, sourceSchema)
	if err != nil {
		return resources.ID{}, err
	}
	var selected resources.ID
	for _, reference := range references {
		if !strings.EqualFold(reference.Type, targetType) {
			continue
		}
		id, err := resources.ParseResource(reference.ID)
		if err != nil {
			return resources.ID{}, fmt.Errorf("invalid related target resource ID")
		}
		if !selected.IsEmpty() && !resources.IDEquals(selected, id) {
			return resources.ID{}, fmt.Errorf("delegation requires exactly one distinct target resource")
		}
		selected = id
	}
	if selected.IsEmpty() {
		return resources.ID{}, fmt.Errorf("delegation requires exactly one distinct target resource")
	}
	return selected, nil
}

// ValidateDelegationBinding checks consent and common ownership boundaries before saving a binding.
func ValidateDelegationBinding(source, target ResourceMetadata, targetRecipe *EnvironmentDefinition, previousTargetID string) error {
	sourceID, err := resources.ParseResource(source.ResourceID)
	if err != nil {
		return fmt.Errorf("invalid delegating Radius resource ID")
	}
	targetID, err := resources.ParseResource(target.ResourceID)
	if err != nil {
		return fmt.Errorf("invalid target Radius resource ID")
	}
	if sourceID.FindScope("radius") == "" || targetID.FindScope("radius") == "" ||
		!strings.EqualFold(sourceID.RootScope(), targetID.RootScope()) ||
		source.EnvironmentID == "" || !strings.EqualFold(source.EnvironmentID, target.EnvironmentID) ||
		!strings.EqualFold(source.ApplicationID, target.ApplicationID) {
		return fmt.Errorf("delegation requires the same tenant, plane, resource group, application, and environment")
	}
	if resources.IDEquals(sourceID, targetID) {
		return fmt.Errorf("a resource cannot delegate provisioning to itself")
	}
	if previousTargetID != "" && !strings.EqualFold(previousTargetID, target.ResourceID) {
		return fmt.Errorf("delete the delegating resource before recreating it against a different target")
	}
	return ValidateDelegationConsent(sourceID.Type(), targetRecipe)
}

// ValidateDelegationConsent checks the target registration, not the scope or
// lifetime of a specific instance. Dynamic RP verifies those before binding.
func ValidateDelegationConsent(sourceType string, targetRecipe *EnvironmentDefinition) error {
	if targetRecipe == nil || targetRecipe.DelegatesTo != "" || targetRecipe.DelegateWhen != nil ||
		(targetRecipe.Driver != TemplateKindBicep && targetRecipe.Driver != TemplateKindTerraform) {
		return fmt.Errorf("the delegation target must run a provisioning recipe")
	}
	for _, accepted := range targetRecipe.AcceptsDelegationFrom {
		if strings.EqualFold(accepted, sourceType) {
			return nil
		}
	}
	return fmt.Errorf("the target recipe does not accept delegation from resource type %q", sourceType)
}
