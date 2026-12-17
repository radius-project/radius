// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corerp "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Resolver lives for one preflight only. Environment and pack declarations in
// this deployment take precedence over previously stored versions.
type Resolver struct {
	registry     Registry
	inline       map[string][]byte
	environments map[string]map[string]*recipes.EnvironmentDefinition
	schemas      map[string]map[string]any
}

// NewResolver creates a request-scoped view of the registry.
func NewResolver(registry Registry) *Resolver {
	return &Resolver{
		registry: registry, inline: map[string][]byte{},
		environments: map[string]map[string]*recipes.EnvironmentDefinition{}, schemas: map[string]map[string]any{},
	}
}

// Candidate avoids a second engine request for ordinary workloads. This is
// only a fast negative check: expressions and inline packs go to preflight.
func (l *Resolver) Candidate(ctx context.Context, template, parameters map[string]any) (bool, error) {
	declarations, _ := template["resources"].(map[string]any)
	imports, _ := template["imports"].(map[string]any)
	inline := false
	for _, raw := range declarations {
		decl, _ := raw.(map[string]any)
		typ, _, _ := strings.Cut(fmt.Sprint(decl["type"]), "@")
		if decl["existing"] != true && (strings.EqualFold(typ, "Radius.Core/environments") || strings.EqualFold(typ, corerp.RecipePackResourceType)) {
			inline = true
			break
		}
	}
	for _, raw := range declarations {
		decl, _ := raw.(map[string]any)
		if decl["existing"] == true || decl["condition"] == false {
			continue
		}
		if child := delegationModuleTemplate(decl); child != nil {
			if possible, err := l.Candidate(ctx, child, nil); err != nil || possible {
				return possible, err
			}
			continue
		}
		alias, _ := decl["import"].(string)
		extension, _ := imports[alias].(map[string]any)
		provider, _ := extension["provider"].(string)
		typ, _, _ := strings.Cut(fmt.Sprint(decl["type"]), "@")
		if !strings.HasPrefix(strings.ToLower(provider), "radius") || !dynamicType(typ) {
			continue
		}
		body, _ := decl["properties"].(map[string]any)
		props, _ := body["properties"].(map[string]any)
		if inline || decl["condition"] != nil || decl["copy"] != nil || props == nil || reservedFields(body, props) {
			return true, nil
		}
		value, specified := props["environment"]
		if !specified {
			continue
		}
		environment, _ := value.(string)
		if strings.HasPrefix(environment, "[parameters('") && strings.HasSuffix(environment, "')]") {
			name := environment[len("[parameters('") : len(environment)-len("')]")]
			declared, _ := template["parameters"].(map[string]any)
			param, _ := declared[name].(map[string]any)
			if !strings.EqualFold(fmt.Sprint(param["type"]), "string") {
				return true, nil
			}
			argument, _ := parameters[name].(map[string]any)
			environment, _ = argument["value"].(string)
		}
		if environment == "" || strings.HasPrefix(environment, "[") {
			return true, nil
		}
		if strings.Contains(strings.ToLower(environment), "/providers/applications.core/environments/") {
			continue
		}
		defs, err := l.recipes(ctx, environment)
		if err != nil || defs[strings.ToLower(typ)] != nil {
			return true, err
		}
	}
	return false, nil
}

func (l *Resolver) declarations(ops []preflight.Operation) error {
	for _, op := range ops {
		if err := l.declarations(op.Children); err != nil {
			return err
		}
		if op.Kind != preflight.KindWrite || op.ID == nil || op.Type == nil ||
			(!strings.EqualFold(*op.Type, "Radius.Core/environments") && !strings.EqualFold(*op.Type, corerp.RecipePackResourceType)) {
			continue
		}
		key := strings.ToLower(*op.ID)
		if op.Body == nil || l.inline[key] != nil {
			return errors.New("delegation requires one concrete definition of each environment and recipe pack")
		}
		l.inline[key] = op.Body.Content
	}
	return nil
}

func (l *Resolver) read(ctx context.Context, id resources.ID, kind string, result any) error {
	if id.FindScope("radius") == "" || !strings.EqualFold(id.Type(), kind) {
		return fmt.Errorf("expected a Radius %s resource", kind)
	}
	body := l.inline[strings.ToLower(id.String())]
	if body == nil {
		var err error
		body, err = l.registry.DelegationMetadata(ctx, id.String())
		if err != nil {
			return fmt.Errorf("read %s for delegation: %w", kind, err)
		}
	}
	return json.Unmarshal(body, result)
}

func (l *Resolver) recipes(ctx context.Context, environment string) (map[string]*recipes.EnvironmentDefinition, error) {
	key := strings.ToLower(environment)
	if defs, ok := l.environments[key]; ok {
		return defs, nil
	}
	env, err := resources.ParseResource(environment)
	if err != nil {
		return nil, errors.New("delegation requires a resolved Radius environment ID")
	}
	var record struct {
		Properties struct {
			RecipePacks []string `json:"recipePacks"`
		} `json:"properties"`
	}
	if err := l.read(ctx, env, "Radius.Core/environments", &record); err != nil {
		return nil, err
	}
	definitions := map[string]*recipes.EnvironmentDefinition{}
	packs := map[string]string{}
	for _, pack := range record.Properties.RecipePacks {
		if !strings.Contains(pack, "/") {
			pack = env.RootScope() + "/providers/" + corerp.RecipePackResourceType + "/" + pack
		}
		id, err := resources.ParseResource(pack)
		if err != nil || !strings.EqualFold(id.PlaneScope(), env.PlaneScope()) {
			return nil, errors.New("invalid recipe pack identity")
		}
		var resource struct {
			Properties struct {
				Recipes map[string]struct {
					Kind                  string                      `json:"kind"`
					DelegateWhen          *corerp.DelegationCondition `json:"delegateWhen"`
					DelegatesTo           string                      `json:"delegatesTo"`
					AcceptsDelegationFrom []string                    `json:"acceptsDelegationFrom"`
				} `json:"recipes"`
			} `json:"properties"`
		}
		if err := l.read(ctx, id, corerp.RecipePackResourceType, &resource); err != nil {
			return nil, err
		}
		for name, entry := range resource.Properties.Recipes {
			folded := strings.ToLower(name)
			if _, exists := packs[folded]; exists {
				return nil, fmt.Errorf("ambiguous recipe registration for %q", name)
			}
			packs[folded] = id.String()
			if entry.Kind == corerp.RecipeKindDelegated || entry.DelegateWhen != nil || len(entry.AcceptsDelegationFrom) > 0 {
				definitions[folded] = &recipes.EnvironmentDefinition{
					Driver: entry.Kind, ResourceType: name, DelegateWhen: entry.DelegateWhen,
					DelegatesTo: entry.DelegatesTo, AcceptsDelegationFrom: entry.AcceptsDelegationFrom,
				}
			}
		}
	}
	for name, def := range definitions {
		if c := def.DelegateWhen; c != nil {
			target := strings.ToLower(c.DelegatesTo)
			if packs[name] != packs[target] || recipes.ValidateDelegationConsent(name, definitions[target]) != nil {
				return nil, fmt.Errorf("delegateWhen for %q requires target consent in the same recipe pack", name)
			}
		}
	}
	l.environments[key] = definitions
	return definitions, nil
}

func (l *Resolver) schema(ctx context.Context, id resources.ID, version string) (map[string]any, error) {
	key := strings.ToLower(id.PlaneScope()+"/"+id.Type()) + "@" + version
	if fields, ok := l.schemas[key]; ok {
		return fields, nil
	}
	fields, err := l.registry.DelegationSchema(ctx, id, version)
	if err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("missing registered schema")
	}
	l.schemas[key] = fields
	return fields, nil
}
