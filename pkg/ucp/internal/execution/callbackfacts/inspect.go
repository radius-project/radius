// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package callbackfacts inspects a closed set of routed PUTs. Its observations
// are not execution authority: template provenance and complete semantic
// resolution remain prerequisites for a WorkResolver.
package callbackfacts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// ResourceGetter supplies live server-owned state, never provider assertions
// or a stale-cache fallback. The host owns its authentication and configuration.
type ResourceGetter interface {
	Get(context.Context, string, ...database.GetOptions) (*database.Object, error)
}

// ReadObservation identifies one observed resource revision. Multiple reads
// are nontransactional; these values are not a reusable authorization binding.
type ReadObservation struct {
	ResourceID string
	ETag       string
}

// PUTFacts contains isolated observations of input and live direct references.
// DirectChecks includes the route check but not transitive, template, recipe,
// or administrative safety checks. Facts alone must never authorize work.
type PUTFacts struct {
	InputHash    string
	Application  string
	Environment  string
	DirectChecks []authorization.Check
	Reads        []ReadObservation
}

// Inspector has no policy, approval, operation, or runtime side effects.
type Inspector struct {
	catalog      *authorization.Catalog
	resources    ResourceGetter
	declarations *dependency.Resolver
}

// NewInspector requires a trusted catalog and live resource reader.
func NewInspector(catalog *authorization.Catalog, resources ResourceGetter) (*Inspector, error) {
	if catalog == nil || resources == nil {
		return nil, fmt.Errorf("PUT inspection requires a catalog and live resource reader")
	}
	return &Inspector{catalog: catalog, resources: resources, declarations: dependency.NewResolver()}, nil
}

// Inspect observes recipe-free application/container PUT input. The host must
// supply the actual routed input, not asserted approval bounds. Input is copied
// before any reads, and no input or read result is retained across calls.
func (i *Inspector) Inspect(ctx context.Context, input model.Input) (PUTFacts, error) {
	if err := ctx.Err(); err != nil {
		return PUTFacts{}, err
	}
	if i == nil || i.catalog == nil || i.resources == nil || i.declarations == nil {
		return PUTFacts{}, fmt.Errorf("PUT inspector is not initialized")
	}
	input.Body = slices.Clone(input.Body)
	if input.Method != http.MethodPut || input.Recipe != nil {
		return PUTFacts{}, fmt.Errorf("inspection supports only recipe-free PUT input")
	}
	hash, err := input.Hash()
	if err != nil {
		return PUTFacts{}, err
	}
	id, err := resourceID(input.Path)
	if err != nil {
		return PUTFacts{}, err
	}
	typ := strings.ToLower(id.Type())
	isContainer := typ == "applications.core/containers"
	if !((typ == "applications.core/applications" || isContainer) && input.APIVersion == "2023-10-01-preview" ||
		typ == "radius.core/applications" && input.APIVersion == "2025-08-01-preview") {
		return PUTFacts{}, fmt.Errorf("unsupported PUT type/version %s@%s", id.Type(), input.APIVersion)
	}
	declared, err := i.declarations.Inspect(ctx, input)
	if err != nil {
		return PUTFacts{}, err
	}
	mapping, err := i.catalog.MapRequest(input.Method, input.Path)
	if err != nil {
		return PUTFacts{}, err
	}
	if mapping.Kind != authorization.ResourceRequest || len(mapping.Checks) != 1 ||
		!model.SameID(mapping.Checks[0].Target, input.Path) ||
		!model.SameID(mapping.Checks[0].Permission, id.Type()+"/write") {
		return PUTFacts{}, fmt.Errorf("PUT route does not map to its resource write")
	}
	var body map[string]any
	if err := json.Unmarshal(input.Body, &body); err != nil {
		return PUTFacts{}, err
	}
	if err := validateBody(body, id, isContainer); err != nil {
		return PUTFacts{}, err
	}

	reads := &inspectionReads{reader: i.resources, objects: map[string]*database.Object{}}
	environment := declared.Environment
	if isContainer {
		obj, err := reads.get(ctx, declared.Application)
		if err != nil {
			return PUTFacts{}, err
		}
		var application datamodel.Application
		if err := obj.As(&application); err != nil {
			return PUTFacts{}, fmt.Errorf("decode application: %w", err)
		}
		environment = application.Properties.Environment
		if declared.Environment != "" && !model.SameID(declared.Environment, environment) {
			return PUTFacts{}, fmt.Errorf("container environment differs from its live application's environment")
		}
	}
	envID, err := resourceID(environment)
	if err != nil {
		return PUTFacts{}, fmt.Errorf("resolve environment: %w", err)
	}
	if !model.SameID(envID.Type(), datamodel.EnvironmentResourceType) &&
		!model.SameID(envID.Type(), datamodel.EnvironmentResourceType_v20250801preview) {
		return PUTFacts{}, fmt.Errorf("association does not reference an environment")
	}
	envObject, err := reads.get(ctx, environment)
	if err != nil {
		return PUTFacts{}, err
	}
	if model.SameID(envID.Type(), datamodel.EnvironmentResourceType) {
		var environment datamodel.Environment
		err = envObject.As(&environment)
	} else {
		var environment datamodel.Environment_v20250801preview
		err = envObject.As(&environment)
	}
	if err != nil {
		return PUTFacts{}, fmt.Errorf("decode environment: %w", err)
	}
	// Only the isolated reference-check view is completed. The input hash
	// still binds the original body, not this inferred environment field.
	properties := body["properties"].(map[string]any)
	properties["environment"] = environment
	extra, err := i.catalog.ReferenceChecks(input.Method, input.Path, body, authorization.ReferenceOptions{})
	if err != nil {
		return PUTFacts{}, fmt.Errorf("direct reference checks: %w", err)
	}
	declared.Dependencies = append(declared.Dependencies, environment)
	for _, c := range extra {
		if !slices.ContainsFunc(declared.Dependencies, func(d string) bool { return model.SameID(d, c.Target) }) {
			return PUTFacts{}, fmt.Errorf("reference check does not match a typed declaration")
		}
		if _, err := reads.get(ctx, c.Target); err != nil {
			return PUTFacts{}, err
		}
	}
	for _, target := range declared.Dependencies {
		if !slices.ContainsFunc(extra, func(c authorization.Check) bool { return model.SameID(c.Target, target) }) {
			return PUTFacts{}, fmt.Errorf("typed reference has no direct catalog check")
		}
	}
	checks := append(mapping.Checks, extra...)
	slices.SortFunc(checks, func(a, b authorization.Check) int {
		return strings.Compare(a.Target+" "+a.Permission, b.Target+" "+b.Permission)
	})
	if err := ctx.Err(); err != nil {
		return PUTFacts{}, err
	}
	return PUTFacts{
		InputHash: hash, Application: strings.ToLower(declared.Application), Environment: strings.ToLower(environment),
		DirectChecks: slices.Compact(checks), Reads: reads.observations(),
	}, nil
}

func validateBody(body map[string]any, id resources.ID, container bool) error {
	if err := exactKeys(body, "properties", "id", "name", "type"); err != nil {
		return err
	}
	for key, expected := range map[string]string{"id": id.String(), "name": id.Name(), "type": id.Type()} {
		if value, present := body[key]; present {
			text, ok := value.(string)
			if !ok || !isASCII(text) || !model.SameID(text, expected) {
				return fmt.Errorf("body %s differs from the routed resource", key)
			}
		}
	}
	properties, ok := body["properties"].(map[string]any)
	if !ok {
		return fmt.Errorf("properties must be an object")
	}
	if err := exactKeys(properties, "application", "environment", "recipe", "container", "connections",
		"extensions", "runtimes", "identity", "resourceProvisioning", "resources"); err != nil {
		return err
	}
	if _, present := properties["recipe"]; present {
		return fmt.Errorf("recipe work is not supported")
	}
	if value, present := properties["environment"]; present && value == nil {
		return fmt.Errorf("environment cannot be null")
	}
	if container {
		for _, key := range []string{"runtimes", "identity"} {
			if _, present := properties[key]; present {
				return fmt.Errorf("container %s is not supported by PUT inspection", key)
			}
		}
		if value, present := properties["resourceProvisioning"]; present && value != "internal" {
			return fmt.Errorf("only internal container provisioning is supported")
		}
		if value, present := properties["resources"]; present {
			list, ok := value.([]any)
			if !ok || len(list) != 0 {
				return fmt.Errorf("manual container resources are not supported")
			}
		}
	}
	return nil
}

func exactKeys(object map[string]any, names ...string) error {
	for key := range object {
		for _, name := range names {
			// Reject spelling aliases, not compare resource identities.
			if key != name && strings.EqualFold(key, name) {
				return fmt.Errorf("noncanonical field %q", key)
			}
		}
	}
	return nil
}

// resourceID adds this inspector's closed Radius resource-group scope to the
// shared resource parser and authorization target validation.
func resourceID(value string) (resources.ID, error) {
	if !isASCII(value) {
		return resources.ID{}, fmt.Errorf("resource ID must be ASCII")
	}
	if _, err := authorization.ScopeContains(value, value); err != nil {
		return resources.ID{}, err
	}
	id, err := resources.ParseResource(value)
	if err != nil {
		return resources.ID{}, err
	}
	scopes := id.ScopeSegments()
	if !id.IsResource() || id.String() != value || id.IsExtensionResource() || len(scopes) != 2 ||
		scopes[0].Type != "radius" || !model.SameID(scopes[1].Type, "resourceGroups") {
		return resources.ID{}, fmt.Errorf("expected a canonical Radius resource-group resource ID")
	}
	return id, nil
}

func isASCII(value string) bool {
	return !strings.ContainsFunc(value, func(r rune) bool { return r > 127 })
}

type inspectionReads struct {
	reader  ResourceGetter
	objects map[string]*database.Object
}

func (r *inspectionReads) get(ctx context.Context, target string) (*database.Object, error) {
	id, err := resourceID(target)
	if err != nil {
		return nil, err
	}
	key := strings.ToLower(target)
	if obj, ok := r.objects[key]; ok {
		return obj, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, err := r.reader.Get(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", target, err)
	}
	if obj == nil || !isASCII(obj.ID) || !model.SameID(obj.ID, target) || obj.ETag == "" {
		return nil, fmt.Errorf("read %s returned missing or mismatched metadata", target)
	}
	obj, err = obj.DeepCopy()
	if err != nil {
		return nil, fmt.Errorf("copy %s: %w", target, err)
	}
	data, ok := obj.Data.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("read %s returned non-object data", target)
	}
	if err := exactKeys(data, "id", "type", "name", "properties"); err != nil {
		return nil, err
	}
	for field, expected := range map[string]string{"id": target, "type": id.Type()} {
		value, ok := data[field].(string)
		if !ok || !isASCII(value) || !model.SameID(value, expected) {
			return nil, fmt.Errorf("read %s returned a mismatched %s", target, field)
		}
	}
	properties, ok := data["properties"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("read %s returned missing or invalid properties", target)
	}
	if err := exactKeys(properties, "environment"); err != nil {
		return nil, err
	}
	r.objects[key] = obj
	return obj, nil
}

func (r *inspectionReads) observations() []ReadObservation {
	result := make([]ReadObservation, 0, len(r.objects))
	for id, obj := range r.objects {
		result = append(result, ReadObservation{ResourceID: id, ETag: obj.ETag})
	}
	slices.SortFunc(result, func(a, b ReadObservation) int { return strings.Compare(a.ResourceID, b.ResourceID) })
	return result
}
