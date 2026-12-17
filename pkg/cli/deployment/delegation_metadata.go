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

package deployment

import (
	"context"
	"fmt"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/clients"
	corerp "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/schema"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

// NewDelegationPlanner uses registered types and effective recipes, not resource PUT arrival order.
func NewDelegationPlanner(loader configloader.ConfigurationLoader, ucp *v20231001preview.ClientFactory, armOptions *arm.ClientOptions) func(context.Context, clients.DeploymentOptions, string) (map[string]any, error) {
	return func(ctx context.Context, options clients.DeploymentOptions, scope string) (map[string]any, error) {
		if options.Providers == nil || options.Providers.Radius == nil || options.Providers.Radius.EnvironmentID == "" {
			return options.Template, nil
		}
		environment := options.Providers.Radius.EnvironmentID
		definitions := map[string]*recipes.EnvironmentDefinition{}
		schemas := map[string]map[string]any{}
		var load func(map[string]any, string, clients.DeploymentParameters) error
		load = func(template map[string]any, path string, parameters clients.DeploymentParameters) error {
			declarations, _ := template["resources"].(map[string]any)
			imports, _ := template["imports"].(map[string]any)
			for symbol, raw := range declarations {
				declaration, _ := raw.(map[string]any)
				if declaration["existing"] == true {
					continue
				}
				if child := delegationModuleTemplate(declaration); child != nil {
					childParameters := clients.DeploymentParameters{}
					moduleProperties, _ := declaration["properties"].(map[string]any)
					arguments, _ := moduleProperties["parameters"].(map[string]any)
					for name, raw := range arguments {
						argument, _ := raw.(map[string]any)
						if value, ok := deploymentMetadataString(argument["value"], template, parameters); ok &&
							!delegationUsesSecureParameter(argument["value"], template, nil, nil, map[string]bool{}) {
							childParameters[name] = bicep.NewParameter(value)
						} else {
							// A supplied but unresolved argument must not select the child's default.
							childParameters[name] = nil
						}
					}
					if err := load(child, path+symbol+"/", childParameters); err != nil {
						return err
					}
					continue
				}
				importName, _ := declaration["import"].(string)
				importDefinition, _ := imports[importName].(map[string]any)
				provider, _ := importDefinition["provider"].(string)
				if !strings.HasPrefix(strings.ToLower(provider), "radius") {
					continue
				}
				resourceType, apiVersion, _ := strings.Cut(fmt.Sprint(declaration["type"]), "@")
				namespace, name, _ := strings.Cut(resourceType, "/")
				if strings.EqualFold(namespace, "Radius.Core") || strings.HasPrefix(strings.ToLower(namespace), "applications.") {
					// Static RPs retain their existing provisioning paths; grouping is handled by Dynamic RP.
					continue
				}
				details, err := ucp.NewResourceTypesClient().Get(ctx, "local", namespace, name, nil)
				if err != nil {
					return fmt.Errorf("failed to load deployment resource type %q: %w", resourceType, err)
				}
				manual := false
				for _, capability := range details.Properties.Capabilities {
					if capability != nil && *capability == datamodel.CapabilityManualResourceProvisioning {
						manual = true
					}
				}
				if manual {
					continue
				}
				body, _ := declaration["properties"].(map[string]any)
				properties, _ := body["properties"].(map[string]any)
				definition, declared, err := deploymentDeclaredRecipe(ctx, template, properties["environment"], parameters, scope, resourceType, armOptions)
				if err != nil {
					return fmt.Errorf("failed to load deployment recipe for %q: %w", resourceType, err)
				}
				resourceEnvironment := environment
				if value, present := properties["environment"]; present && !declared {
					var resolved bool
					resourceEnvironment, resolved = deploymentMetadataString(value, template, parameters)
					if !resolved {
						text, _ := value.(string)
						match := symbolicIDReference.FindStringSubmatch(text)
						if len(match) != 2 {
							return fmt.Errorf("cannot resolve deployment environment for %q", resourceType)
						}
						env, _ := declarations[match[1]].(map[string]any)
						envType, _, _ := strings.Cut(fmt.Sprint(env["type"]), "@")
						if envType == "Applications.Core/environments" {
							continue
						}
						envBody, _ := env["properties"].(map[string]any)
						envName, ok := deploymentMetadataString(envBody["name"], template, parameters)
						if !ok || (envType != "Radius.Core/environments" && envType != "Applications.Core/environments") {
							return fmt.Errorf("cannot resolve deployment environment for %q", resourceType)
						}
						resourceEnvironment = scope + "/providers/" + envType + "/" + envName
					}
				}
				if !declared && strings.Contains(strings.ToLower(resourceEnvironment), "/providers/applications.core/environments/") {
					continue
				}
				metadata := recipes.ResourceMetadata{
					ResourceID:    scope + "/providers/" + resourceType + "/deployment-planning",
					EnvironmentID: resourceEnvironment,
				}
				if !declared {
					definition, err = loader.LoadRecipe(ctx, &metadata)
				}
				if err != nil {
					return fmt.Errorf("failed to load deployment recipe for %q: %w", resourceType, err)
				}

				if definition.Driver == corerp.RecipeKindDelegated || definition.DelegateWhen != nil {
					propertiesSchema, err := schema.GetSchema(ctx, ucp, metadata.ResourceID, resourceType, apiVersion)
					if err != nil {
						return fmt.Errorf("failed to load typed delegation relationships for %q: %w", resourceType, err)
					}
					if condition := definition.DelegateWhen; condition != nil {
						if properties == nil {
							return fmt.Errorf("cannot resolve delegateWhen on expression-valued properties for %q", symbol)
						}
						input := map[string]any{}
						if raw, supplied := properties[condition.Property]; supplied {
							value, ok := deploymentMetadataString(raw, template, parameters)
							if !ok || delegationUsesSecureParameter(raw, template, nil, nil, map[string]bool{}) {
								return fmt.Errorf("cannot resolve delegateWhen property %q for %q from a non-secret literal or parameter", condition.Property, symbol)
							}
							input[condition.Property] = value
						}
						definition, err = definition.SelectForResource(input, propertiesSchema)
						if err != nil {
							return fmt.Errorf("cannot select recipe for %q: %w", symbol, err)
						}
					}
					if definition.Driver == corerp.RecipeKindDelegated {
						schemas[path+symbol] = propertiesSchema
					}
				}
				definitions[path+symbol] = definition
			}
			return nil
		}
		if err := load(options.Template, "", options.Parameters); err != nil {
			return nil, err
		}
		return PlanDelegatedResources(options.Template, scope, definitions, schemas)
	}
}

// deploymentMetadataString resolves literal or directly parameterized metadata, not resource outputs.
func deploymentMetadataString(value any, template map[string]any, parameters clients.DeploymentParameters) (string, bool) {
	text, ok := value.(string)
	if !ok {
		return "", false
	}
	if !strings.HasPrefix(text, "[") {
		return text, true
	}
	if !strings.HasSuffix(text, "]") {
		return "", false
	}
	arguments := delegationARMArguments(text[1:len(text)-1], "parameters")
	if len(arguments) != 1 || !strings.HasPrefix(arguments[0], "'") || armQuotedEnd(arguments[0], 0) != len(arguments[0]) {
		return "", false
	}
	name := strings.ReplaceAll(arguments[0][1:len(arguments[0])-1], "''", "'")
	for provided, parameter := range parameters {
		if strings.EqualFold(provided, name) {
			result, ok := parameter["value"].(string)
			return result, ok
		}
	}
	declared, _ := template["parameters"].(map[string]any)
	for parameter, definition := range declared {
		if strings.EqualFold(parameter, name) {
			value, _ := bicep.DefaultValue(definition)
			result, ok := value.(string)
			return result, ok && !strings.HasPrefix(result, "[")
		}
	}
	return "", false
}

func deploymentDeclaredRecipe(ctx context.Context, template map[string]any, environmentValue any, parameters clients.DeploymentParameters, scope, resourceType string, armOptions *arm.ClientOptions) (*recipes.EnvironmentDefinition, bool, error) {
	environment, _ := environmentValue.(string)
	match := symbolicIDReference.FindStringSubmatch(environment)
	if len(match) != 2 {
		return nil, false, nil
	}
	declarations, _ := template["resources"].(map[string]any)
	declaration, _ := declarations[match[1]].(map[string]any)
	if declaration["existing"] == true || declaration["type"] != "Radius.Core/environments@2025-08-01-preview" {
		return nil, false, nil
	}
	body, _ := declaration["properties"].(map[string]any)
	properties, _ := body["properties"].(map[string]any)
	packs, _ := properties["recipePacks"].([]any)
	var definition *recipes.EnvironmentDefinition
	for _, value := range packs {
		var registrations map[string]any
		reference, _ := value.(string)
		packMatch := symbolicIDReference.FindStringSubmatch(reference)
		if strings.HasSuffix(reference, ".name]") {
			packMatch = symbolicIDReference.FindStringSubmatch(strings.TrimSuffix(reference, ".name]") + ".id]")
		}
		if len(packMatch) != 2 {
			if name, ok := deploymentMetadataString(reference, template, parameters); ok && !strings.Contains(name, "/") {
				for symbol, raw := range declarations {
					pack, _ := raw.(map[string]any)
					if pack["type"] != "Radius.Core/recipePacks@2025-08-01-preview" {
						continue
					}
					body, _ := pack["properties"].(map[string]any)
					declaredName, _ := deploymentMetadataString(body["name"], template, parameters)
					if declaredName == name {
						packMatch = []string{"", symbol}
						break
					}
				}
			}
		}
		if len(packMatch) == 2 {
			pack, _ := declarations[packMatch[1]].(map[string]any)
			if pack["existing"] != true {
				packBody, _ := pack["properties"].(map[string]any)
				packProperties, _ := packBody["properties"].(map[string]any)
				registrations, _ = packProperties["recipes"].(map[string]any)
			} else {
				packBody, _ := pack["properties"].(map[string]any)
				name, ok := deploymentMetadataString(packBody["name"], template, parameters)
				if !ok {
					return nil, true, fmt.Errorf("cannot resolve declared recipe pack identity")
				}
				reference = scope + "/providers/Radius.Core/recipePacks/" + name
			}
		}
		if registrations != nil {
			for registeredType, raw := range registrations {
				if !strings.EqualFold(registeredType, resourceType) {
					continue
				}
				if definition != nil {
					return nil, true, fmt.Errorf("resource type %q is defined in multiple recipe packs", resourceType)
				}
				registration, _ := raw.(map[string]any)
				kind, ok := deploymentMetadataString(registration["kind"], template, parameters)
				if !ok {
					return nil, true, fmt.Errorf("cannot resolve declared recipe kind for %q", resourceType)
				}
				definition = &recipes.EnvironmentDefinition{Driver: kind}
				if raw, exists := registration["delegateWhen"]; exists {
					condition, _ := raw.(map[string]any)
					property, propertyOK := deploymentMetadataString(condition["property"], template, parameters)
					equals, equalsOK := deploymentMetadataString(condition["equals"], template, parameters)
					target, targetOK := deploymentMetadataString(condition["delegatesTo"], template, parameters)
					if !propertyOK || !equalsOK || !targetOK || delegationUsesSecureParameter(raw, template, nil, nil, map[string]bool{}) {
						return nil, true, fmt.Errorf("cannot resolve declared delegateWhen for %q", resourceType)
					}
					definition.DelegateWhen = &corerp.DelegationCondition{Property: property, Equals: equals, DelegatesTo: target}
				}
				if target, exists := registration["delegatesTo"]; exists {
					var ok bool
					definition.DelegatesTo, ok = deploymentMetadataString(target, template, parameters)
					if !ok {
						return nil, true, fmt.Errorf("cannot resolve declared delegation target type for %q", resourceType)
					}
				}
				if accepted, exists := registration["acceptsDelegationFrom"]; exists {
					values, ok := accepted.([]any)
					if !ok {
						return nil, true, fmt.Errorf("cannot resolve declared delegation acceptance for %q", resourceType)
					}
					for _, value := range values {
						acceptedType, ok := deploymentMetadataString(value, template, parameters)
						if !ok {
							return nil, true, fmt.Errorf("cannot resolve declared delegation acceptance for %q", resourceType)
						}
						definition.AcceptsDelegationFrom = append(definition.AcceptsDelegationFrom, acceptedType)
					}
				}
			}
			continue
		}
		id, ok := deploymentMetadataString(reference, template, parameters)
		if !ok {
			return nil, true, fmt.Errorf("cannot resolve declared environment recipe pack")
		}
		if !strings.Contains(id, "/") {
			id = scope + "/providers/Radius.Core/recipePacks/" + id
		}
		pack, err := configloader.FetchRecipePack(ctx, id, armOptions)
		if err != nil {
			return nil, true, err
		}
		if pack.Properties == nil {
			return nil, true, fmt.Errorf("recipe pack %q has no properties", id)
		}
		for registeredType, registration := range pack.Properties.Recipes {
			if !strings.EqualFold(registeredType, resourceType) {
				continue
			}
			if definition != nil {
				return nil, true, fmt.Errorf("resource type %q is defined in multiple recipe packs", resourceType)
			}
			if registration == nil || registration.Kind == nil {
				return nil, true, fmt.Errorf("recipe pack %q has no recipe kind for %q", id, resourceType)
			}
			definition = &recipes.EnvironmentDefinition{Driver: string(*registration.Kind)}
			if condition := registration.DelegateWhen; condition != nil {
				definition.DelegateWhen = &corerp.DelegationCondition{
					Property: to.String(condition.Property), Equals: to.String(condition.Equals), DelegatesTo: to.String(condition.DelegatesTo),
				}
			}
			if registration.DelegatesTo != nil {
				definition.DelegatesTo = *registration.DelegatesTo
			}
			for _, accepted := range registration.AcceptsDelegationFrom {
				if accepted != nil {
					definition.AcceptsDelegationFrom = append(definition.AcceptsDelegationFrom, *accepted)
				}
			}
		}
	}
	if definition == nil {
		return nil, true, fmt.Errorf("could not find recipe for %q in declared environment", resourceType)
	}
	return definition, true, nil
}
