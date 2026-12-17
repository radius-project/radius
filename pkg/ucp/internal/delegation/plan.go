// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package delegation groups evaluated Radius writes by their consenting recipe owner.
package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	corerp "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// ErrInvalidInput identifies a caller-facing planning error. Registry and
// transport failures must not expose their details in deployment responses.
var ErrInvalidInput = errors.New("invalid delegated provisioning input")

// Registry reads only environment/pack metadata and registered resource schemas.
type Registry interface {
	DelegationMetadata(ctx context.Context, id string) ([]byte, error)
	DelegationSchema(ctx context.Context, id resources.ID, version string) (map[string]any, error)
}

// Group identifies the submitted members and the owner that must reconcile
// them, even when the template only reads that owner.
type Group struct {
	Owner   string
	Members []string
}

// Plan holds only identities and server-selected definitions, never desired values.
type Plan struct {
	Groups      []Group
	definitions map[string]*recipes.EnvironmentDefinition
	schemas     map[string]map[string]any
	owners      map[string]string
}

type participant struct {
	symbol     string
	module     string
	metadata   recipes.ResourceMetadata
	definition *recipes.EnvironmentDefinition
	target     resources.ID
}

// Resolve uses the engine's actual operation bodies, not the client's view of
// parameters, compiled expressions, resource names or ownership.
func (lookup *Resolver) Resolve(ctx context.Context, deployment preflight.Deployment) (*Plan, error) {
	if err := lookup.declarations(deployment.Operations); err != nil {
		return nil, err
	}
	if len(lookup.inline) != 0 {
		clear(lookup.environments)
	}
	p := &Plan{definitions: map[string]*recipes.EnvironmentDefinition{}, schemas: map[string]map[string]any{}, owners: map[string]string{}}
	byID := map[string]participant{}
	var visit func([]preflight.Operation, string) error
	visit = func(ops []preflight.Operation, path string) error {
		for _, op := range ops {
			symbol := ""
			if op.SymbolicName != nil {
				symbol, _, _ = strings.Cut(*op.SymbolicName, "[")
			}
			if op.Kind == preflight.KindNestedDeployment {
				if err := visit(op.Children, path+symbol+"/"); err != nil {
					return err
				}
				continue
			}
			if op.Kind != preflight.KindWrite || op.ID == nil || !strings.HasPrefix(strings.ToLower(*op.ID), "/planes/radius/") {
				continue
			}
			id, err := resources.ParseResource(*op.ID)
			if err != nil {
				return err
			}
			if !dynamicType(id.Type()) {
				continue
			}
			if op.Body == nil {
				return errors.New("delegation requires the preflight write body")
			}
			var body map[string]any
			if err := json.Unmarshal(op.Body.Content, &body); err != nil {
				return err
			}
			props, _ := body["properties"].(map[string]any)
			if reservedFields(body, props) {
				return fmt.Errorf("%w: delegation transport fields are reserved for the server", ErrInvalidInput)
			}
			environment, ok := props["environment"].(string)
			if !ok && props["environment"] != nil {
				return fmt.Errorf("%w: the environment of %q is not resolved", ErrInvalidInput, symbol)
			}
			if environment == "" || strings.Contains(strings.ToLower(environment), "/providers/applications.core/environments/") {
				continue
			}
			definitions, err := lookup.recipes(ctx, environment)
			if err != nil {
				return err
			}
			def := definitions[strings.ToLower(id.Type())]
			if def == nil {
				continue
			}
			if symbol == "" || strings.Contains(symbol, "/") || op.Type == nil || !strings.EqualFold(*op.Type, id.Type()) ||
				op.APIVersion == nil || *op.APIVersion == "" || !strings.EqualFold(id.RootScope(), deployment.Scope) {
				return fmt.Errorf("%w: delegation requires a named resource of the registered type and version in the deployment scope", ErrInvalidInput)
			}
			key := path + symbol
			fields, err := lookup.schema(ctx, id, *op.APIVersion)
			if err != nil {
				return fmt.Errorf("cannot load the delegation schema for %q: %w", key, err)
			}
			def, err = def.SelectForResource(props, fields)
			if err != nil {
				return fmt.Errorf("%w: cannot select the recipe for %q: %w", ErrInvalidInput, key, err)
			}
			if def.Driver != corerp.RecipeKindDelegated && len(def.AcceptsDelegationFrom) == 0 {
				continue
			}
			application, ok := props["application"].(string)
			if !ok && props["application"] != nil {
				return fmt.Errorf("%w: the application of %q is not resolved", ErrInvalidInput, key)
			}
			part := participant{symbol: key, module: path, definition: def, metadata: recipes.ResourceMetadata{
				ResourceID: id.String(), ApplicationID: application, EnvironmentID: environment,
			}}
			if def.Driver == corerp.RecipeKindDelegated {
				part.target, err = recipes.SelectDelegationTarget(props, fields, def.DelegatesTo)
				if err != nil {
					return ownerError(key, props, fields, def.DelegatesTo, err)
				}
				p.schemas[key] = fields
			}
			lower := strings.ToLower(id.String())
			if _, exists := byID[lower]; exists {
				return fmt.Errorf("%w: duplicate delegation participant %q", ErrInvalidInput, key)
			}
			if previous := p.definitions[key]; previous != nil && (previous != def || def.DelegateWhen != nil) {
				return fmt.Errorf("%w: ambiguous delegation definition for %q", ErrInvalidInput, key)
			}
			p.definitions[key], byID[lower] = def, part
		}
		return nil
	}
	if err := visit(deployment.Operations, ""); err != nil {
		return nil, err
	}
	groups := map[string]*Group{}
	for key, part := range byID {
		if part.target.IsEmpty() {
			groups[key] = &Group{Owner: part.metadata.ResourceID}
		}
	}
	for _, member := range byID {
		if member.target.IsEmpty() {
			continue
		}
		key := strings.ToLower(member.target.String())
		owner, declared := byID[key]
		if declared {
			if member.definition.DelegateWhen != nil && member.module != owner.module {
				return nil, fmt.Errorf("%w: conditional delegate %q and its target must be in the same module", ErrInvalidInput, member.symbol)
			}
			if err := recipes.ValidateDelegationBinding(member.metadata, owner.metadata, owner.definition, ""); err != nil {
				return nil, fmt.Errorf("%w: %q: %w", ErrInvalidInput, member.symbol, err)
			}
		} else {
			// A read or an ID cannot prove the stored owner's parent identities.
			// Dynamic RP verifies the actual binding before a member-only write.
			if !strings.EqualFold(member.target.RootScope(), deployment.Scope) {
				return nil, fmt.Errorf("%w: owner of %q must be in the same resource group", ErrInvalidInput, member.symbol)
			}
			defs, err := lookup.recipes(ctx, member.metadata.EnvironmentID)
			if err != nil {
				return nil, err
			}
			if err := recipes.ValidateDelegationConsent(member.definition.ResourceType, defs[strings.ToLower(member.target.Type())]); err != nil {
				return nil, fmt.Errorf("%w: %q: %w", ErrInvalidInput, member.symbol, err)
			}
		}
		if member.definition.DelegateWhen != nil {
			p.owners[member.symbol] = owner.symbol
		}
		if groups[key] == nil {
			groups[key] = &Group{Owner: member.target.String()}
		}
		groups[key].Members = append(groups[key].Members, member.metadata.ResourceID)
	}
	for _, group := range groups {
		slices.Sort(group.Members)
		p.Groups = append(p.Groups, *group)
	}
	slices.SortFunc(p.Groups, func(a, b Group) int { return strings.Compare(a.Owner, b.Owner) })
	return p, nil
}

// Give the author an index, not the value or a potentially sensitive map key.
func ownerError(symbol string, properties, fields map[string]any, targetType string, cause error) error {
	var first string
	for i, value := range annotatedValues(properties, fields, targetType) {
		id, ok := value.(string)
		if !ok || (i > 0 && !strings.EqualFold(first, id)) {
			return fmt.Errorf("%w: %q reference[%d]: %w", ErrInvalidInput, symbol, i, cause)
		}
		first = id
	}
	return fmt.Errorf("%w: cannot resolve the owner of %q: %w", ErrInvalidInput, symbol, cause)
}

// HasDynamicWrites identifies deployments which might use a recipe pack.
func HasDynamicWrites(ops []preflight.Operation) bool {
	for _, op := range ops {
		if op.Kind == preflight.KindWrite && op.ID != nil && strings.HasPrefix(strings.ToLower(*op.ID), "/planes/radius/") {
			if id, err := resources.ParseResource(*op.ID); err == nil && dynamicType(id.Type()) {
				return true
			}
		}
		if HasDynamicWrites(op.Children) {
			return true
		}
	}
	return false
}

func dynamicType(resourceType string) bool {
	namespace, _, _ := strings.Cut(strings.ToLower(resourceType), "/")
	return namespace != "radius.core" && namespace != "system.resources" && namespace != "microsoft.resources" && !strings.HasPrefix(namespace, "applications.")
}

func reservedFields(body, properties map[string]any) bool {
	for key := range body {
		if strings.EqualFold(key, "delegatingResources") {
			return true
		}
	}
	for key := range properties {
		if strings.EqualFold(key, "__radiusDelegatingResources") || strings.EqualFold(key, "__radiusDelegationRevision") {
			return true
		}
	}
	return false
}
