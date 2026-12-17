// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/resourcegroups"
	"github.com/radius-project/radius/pkg/ucp/internal/delegation"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	// environmentReadTimeout bounds one read of an environment or application.
	environmentReadTimeout = 30 * time.Second
	// maxEnvironmentBody bounds the environment or application body UCP decodes.
	maxEnvironmentBody = 4 << 20
)

// environmentAPIVersions are the versions UCP reads each environment type at;
// both carry the cloud provider scope execution.EnvironmentCloudScope reads.
var environmentAPIVersions = map[string]string{
	"applications.core/environments": "2023-10-01-preview",
	"radius.core/environments":       "2025-08-01-preview",
}

// applicationAPIVersions are the versions UCP reads each application type at;
// both carry properties.environment.
var applicationAPIVersions = map[string]string{
	"applications.core/applications": "2023-10-01-preview",
	"radius.core/applications":       "2025-08-01-preview",
}

// recipePackAPIVersions is the version UCP reads a Radius.Core environment's
// recipe packs at.
var recipePackAPIVersions = map[string]string{
	"radius.core/recipepacks": "2025-08-01-preview",
}

// errResourceNotFound means the resource UCP reads does not exist.
var errResourceNotFound = errors.New("the resource does not exist")

// environmentScopes reads an existing environment's cloud scope and an
// existing application's environment from the resource provider that owns
// each, through the routing and transport UCP uses to proxy it.
type environmentScopes struct {
	db     database.Client
	client *http.Client
	// downstream returns the resource provider address for id, or an error
	// wrapping errResourceNotFound when id's resource group does not exist.
	downstream func(ctx context.Context, id resources.ID, apiVersion string) (*url.URL, error)
}

// newEnvironmentScopes routes like the radius plane proxy: a registered
// resource type's address, else defaultDownstream.
func newEnvironmentScopes(db database.Client, transport http.RoundTripper, defaultDownstream string) (*environmentScopes, error) {
	fallback, err := url.Parse(defaultDownstream)
	if err != nil || defaultDownstream == "" {
		return nil, fmt.Errorf("invalid default downstream %q", defaultDownstream)
	}
	return &environmentScopes{
		db:     db,
		client: &http.Client{Transport: transport},
		downstream: func(ctx context.Context, id resources.ID, apiVersion string) (*url.URL, error) {
			address, err := resourcegroups.ValidateDownstream(ctx, db, id, v1.LocationGlobal, apiVersion)
			if errors.Is(err, &resourcegroups.NotFoundError{}) {
				return nil, fmt.Errorf("%w: %w", errResourceNotFound, err)
			}
			if err != nil {
				return nil, err
			}
			if address == nil {
				address = fallback
			}
			return address, nil
		},
	}, nil
}

// NewDelegationRegistry uses the same downstream routing and registered types as the Radius proxy.
func NewDelegationRegistry(db database.Client, transport http.RoundTripper, defaultDownstream string) (delegation.Registry, error) {
	return newEnvironmentScopes(db, transport, defaultDownstream)
}

// DelegationMetadata permits only the two Core resource types needed to select recipes.
func (s *environmentScopes) DelegationMetadata(ctx context.Context, id string) ([]byte, error) {
	_, body, err := s.read(ctx, id, map[string]string{
		"radius.core/environments": "2025-08-01-preview",
		"radius.core/recipepacks":  "2025-08-01-preview",
	})
	return body, err
}

// DelegationSchema resolves the exact version used by the engine, never a client-supplied schema.
func (s *environmentScopes) DelegationSchema(ctx context.Context, id resources.ID, version string) (map[string]any, error) {
	typeID, err := datamodel.ResourceTypeIDFromResourceID(id)
	if err != nil {
		return nil, err
	}
	resourceType, err := database.GetResource[datamodel.ResourceType](ctx, s.db, typeID.String())
	if err != nil {
		return nil, err
	}
	for _, capability := range resourceType.Properties.Capabilities {
		if capability == datamodel.CapabilityManualResourceProvisioning {
			return nil, errors.New("manual provisioning is incompatible with delegation")
		}
	}
	versionID, err := resources.ParseResource(typeID.String() + "/apiVersions/" + version)
	if err != nil || !strings.EqualFold(versionID.Type(), datamodel.APIVersionResourceType) || versionID.Name() != version {
		return nil, errors.New("invalid delegation API version")
	}
	registered, err := database.GetResource[datamodel.APIVersion](ctx, s.db, versionID.String())
	if err != nil {
		return nil, err
	}
	return registered.Properties.Schema, nil
}

// CloudScope implements execution.EnvironmentScopes. Any failure other than a
// missing environment is an error, so the caller fails closed.
func (s *environmentScopes) CloudScope(ctx context.Context, environment string) (execution.CloudScope, error) {
	id, body, err := s.read(ctx, environment, environmentAPIVersions)
	if errors.Is(err, errResourceNotFound) {
		return execution.CloudScope{}, fmt.Errorf("%w: %w", execution.ErrEnvironmentNotFound, err)
	}
	if err != nil {
		return execution.CloudScope{}, err
	}
	return execution.EnvironmentCloudScope(id.Type(), body)
}

// KubernetesNamespace implements execution.EnvironmentScopes. It returns the
// Kubernetes namespace the environment's stored record names, which is empty
// when it names none. Any failure other than a missing environment is an
// error, so the caller fails closed.
func (s *environmentScopes) KubernetesNamespace(ctx context.Context, environment string) (string, error) {
	id, body, err := s.read(ctx, environment, environmentAPIVersions)
	if errors.Is(err, errResourceNotFound) {
		return "", fmt.Errorf("%w: %w", execution.ErrEnvironmentNotFound, err)
	}
	if err != nil {
		return "", err
	}
	namespace, _, err := execution.EnvironmentKubernetesNamespace(id.Type(), body)
	return namespace, err
}

// ApplicationEnvironment implements execution.EnvironmentScopes. It returns
// the application's stored properties.environment, which is empty when the
// record names none. Any failure other than a missing application is an
// error, so the caller fails closed.
func (s *environmentScopes) ApplicationEnvironment(ctx context.Context, application string) (string, error) {
	_, body, err := s.read(ctx, application, applicationAPIVersions)
	if errors.Is(err, errResourceNotFound) {
		return "", fmt.Errorf("%w: %w", execution.ErrApplicationNotFound, err)
	}
	if err != nil {
		return "", err
	}
	return execution.ApplicationRecordEnvironment(body)
}

// ApplicationNamespace implements execution.EnvironmentScopes. It returns
// the Kubernetes namespace the application's stored record resolved, which is
// empty when it has none. Any failure other than a missing application is an
// error, so the caller fails closed.
func (s *environmentScopes) ApplicationNamespace(ctx context.Context, application string) (string, error) {
	_, body, err := s.read(ctx, application, applicationAPIVersions)
	if errors.Is(err, errResourceNotFound) {
		return "", fmt.Errorf("%w: %w", execution.ErrApplicationNotFound, err)
	}
	if err != nil {
		return "", err
	}
	return execution.ApplicationKubernetesNamespace(body)
}

// RecipeRegistration implements execution.EnvironmentScopes. It reads the
// recipe the environment's stored record registers for resourceType: an
// Applications.Core environment's properties.recipes[resourceType][name], or
// the first recipe pack of a Radius.Core environment that has a recipe for
// resourceType, as the recipe engine resolves it. Resource types compare
// case-insensitively; a record that registers one type under several
// spellings is an error. Any failure other than a missing environment or
// registration is an error, so the caller fails closed.
func (s *environmentScopes) RecipeRegistration(ctx context.Context, environment, resourceType, name string) (execution.RecipeRegistration, error) {
	id, body, err := s.read(ctx, environment, environmentAPIVersions)
	if errors.Is(err, errResourceNotFound) {
		return execution.RecipeRegistration{}, fmt.Errorf("%w: %w", execution.ErrEnvironmentNotFound, err)
	}
	if err != nil {
		return execution.RecipeRegistration{}, err
	}
	if !strings.EqualFold(id.Type(), "Radius.Core/environments") {
		var record struct {
			Properties struct {
				Recipes map[string]map[string]struct {
					TemplateKind string `json:"templateKind"`
					TemplatePath string `json:"templatePath"`
				} `json:"recipes"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(body, &record); err != nil {
			return execution.RecipeRegistration{}, fmt.Errorf("decode environment %q: %w", environment, err)
		}
		named, err := recipeForType(record.Properties.Recipes, resourceType)
		if err != nil {
			return execution.RecipeRegistration{}, err
		}
		recipe, ok := named[name]
		if !ok {
			return execution.RecipeRegistration{}, execution.ErrRecipeNotRegistered
		}
		return execution.RecipeRegistration{Kind: recipe.TemplateKind, TemplatePath: recipe.TemplatePath}, nil
	}
	var record struct {
		Properties struct {
			RecipePacks []string `json:"recipePacks"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(body, &record); err != nil {
		return execution.RecipeRegistration{}, fmt.Errorf("decode environment %q: %w", environment, err)
	}
	for _, pack := range record.Properties.RecipePacks {
		_, body, err := s.read(ctx, pack, recipePackAPIVersions)
		if err != nil {
			return execution.RecipeRegistration{}, fmt.Errorf("read recipe pack %q: %w", pack, err)
		}
		var packRecord struct {
			Properties struct {
				Recipes map[string]struct {
					Kind   string `json:"kind"`
					Source string `json:"source"`
				} `json:"recipes"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(body, &packRecord); err != nil {
			return execution.RecipeRegistration{}, fmt.Errorf("decode recipe pack %q: %w", pack, err)
		}
		recipe, err := recipeForType(packRecord.Properties.Recipes, resourceType)
		if errors.Is(err, execution.ErrRecipeNotRegistered) {
			continue
		}
		if err != nil {
			return execution.RecipeRegistration{}, err
		}
		return execution.RecipeRegistration{Kind: recipe.Kind, TemplatePath: recipe.Source}, nil
	}
	return execution.RecipeRegistration{}, execution.ErrRecipeNotRegistered
}

// recipeForType returns recipes' one entry for resourceType, compared
// case-insensitively.
func recipeForType[T any](recipes map[string]T, resourceType string) (T, error) {
	var found T
	matches := 0
	for key, value := range recipes {
		if strings.EqualFold(key, resourceType) {
			found = value
			matches++
		}
	}
	switch matches {
	case 0:
		return found, execution.ErrRecipeNotRegistered
	case 1:
		return found, nil
	default:
		return found, fmt.Errorf("the record registers resource type %q under several spellings", resourceType)
	}
}

// read GETs resource, whose type must be a key of versions, at its version.
func (s *environmentScopes) read(ctx context.Context, resource string, versions map[string]string) (resources.ID, []byte, error) {
	id, err := resources.ParseResource(resource)
	if err != nil {
		return resources.ID{}, nil, fmt.Errorf("%q is not a resource ID: %w", resource, err)
	}
	apiVersion, ok := versions[strings.ToLower(id.Type())]
	if !ok {
		return resources.ID{}, nil, fmt.Errorf("%q is not a supported resource type", resource)
	}
	address, err := s.downstream(ctx, id, apiVersion)
	if err != nil {
		return resources.ID{}, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, environmentReadTimeout)
	defer cancel()
	destination := address.JoinPath(id.String())
	destination.RawQuery = url.Values{"api-version": {apiVersion}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, destination.String(), nil)
	if err != nil {
		return resources.ID{}, nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return resources.ID{}, nil, fmt.Errorf("read %q: %w", resource, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return resources.ID{}, nil, errResourceNotFound
	case resp.StatusCode != http.StatusOK:
		return resources.ID{}, nil, fmt.Errorf("read %q: status %d", resource, resp.StatusCode)
	}
	if media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || media != "application/json" {
		return resources.ID{}, nil, fmt.Errorf("read %q: response is not JSON", resource)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEnvironmentBody+1))
	if err != nil {
		return resources.ID{}, nil, fmt.Errorf("read %q: %w", resource, err)
	}
	if len(body) > maxEnvironmentBody {
		return resources.ID{}, nil, fmt.Errorf("read %q: body exceeds %d bytes", resource, maxEnvironmentBody)
	}
	if !json.Valid(body) {
		return resources.ID{}, nil, fmt.Errorf("read %q: body is not JSON", resource)
	}
	return id, body, nil
}
