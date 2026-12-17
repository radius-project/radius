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

package datamodel

import (
	"context"
	"errors"
	"fmt"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/schema"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// DelegationScope records the server-assigned lifetimes, not the mutable resource ETags.
type DelegationScope struct {
	Environment string `json:"environment"`
	Application string `json:"application,omitempty"`
	Target      string `json:"target"`
}

// SameDelegationScope requires a positive match, including the specific target instance.
func (s *DelegationScope) SameDelegationScope(other *DelegationScope) bool {
	return s != nil && other != nil && s.Environment != "" && s.Target != "" && *s == *other
}

// ReadDelegationScope checks the parent instances and reports whether they are being removed.
func ReadDelegationScope(ctx context.Context, store database.Client, metadata recipes.ResourceMetadata, tenant string) (DelegationScope, bool, error) {
	var scope DelegationScope
	for _, parent := range []struct {
		id, kind string
		token    *string
	}{
		{metadata.EnvironmentID, "Radius.Core/environments", &scope.Environment},
		{metadata.ApplicationID, "Radius.Core/applications", &scope.Application},
	} {
		if parent.id == "" && parent.kind == "Radius.Core/applications" {
			continue
		}
		id, err := resources.ParseResource(parent.id)
		if err != nil || !strings.EqualFold(id.Type(), parent.kind) {
			return scope, false, fmt.Errorf("delegation requires a valid %s ID", parent.kind)
		}
		record, err := database.GetResource[v1.BaseResource](ctx, store, parent.id)
		if errors.Is(err, &database.ErrNotFound{}) && parent.kind == "Radius.Core/applications" {
			return scope, true, nil
		}
		if err != nil {
			return scope, false, err
		}
		if !strings.EqualFold(record.ID, parent.id) || !strings.EqualFold(record.TenantID, tenant) || record.InstanceID == "" {
			return scope, false, fmt.Errorf("delegation requires a verified %s instance", parent.kind)
		}
		*parent.token = record.InstanceID
		if record.DeletionRequested || record.ProvisioningState() == v1.ProvisioningStateDeleting {
			return scope, true, nil
		}
		if state := record.ProvisioningState(); state != "" && state != v1.ProvisioningStateSucceeded {
			return scope, false, fmt.Errorf("delegation requires a ready %s instance", parent.kind)
		}
	}
	return scope, false, nil
}

// SelectDelegationTarget normalizes only schema-annotated identities for the existing selector.
// Desired values remain unchanged, including secrets, arbitrary strings and opaque revisions.
func SelectDelegationTarget(properties, sourceSchema map[string]any, targetType string) (resources.ID, error) {
	if target, err := recipes.SelectDelegationTarget(properties, sourceSchema, targetType); err == nil {
		return target, nil
	}
	normalized, _ := normalizeReferenceIdentity(properties, sourceSchema).(map[string]any)
	return recipes.SelectDelegationTarget(normalized, sourceSchema, targetType)
}

func normalizeReferenceIdentity(value any, field map[string]any) any {
	if _, annotated := field[schema.ResourceReferenceAnnotation]; annotated {
		if id, ok := value.(string); ok {
			return strings.ToLower(id)
		}
	}
	switch value := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(value))
		fields, _ := field["properties"].(map[string]any)
		for key, child := range value {
			childSchema, exists := fields[key]
			if !exists {
				childSchema = field["additionalProperties"]
			}
			nested, _ := childSchema.(map[string]any)
			result[key] = normalizeReferenceIdentity(child, nested)
		}
		return result
	case []any:
		result := make([]any, len(value))
		nested, _ := field["items"].(map[string]any)
		for i, child := range value {
			result[i] = normalizeReferenceIdentity(child, nested)
		}
		return result
	default:
		return value
	}
}
