// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"fmt"
	"slices"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ContextIdentity adapts the authenticated receiver's context to execution
// admission. Only trusted authentication code may install authz.Identity.
// It neither verifies a raw token nor grants resource permissions.
type ContextIdentity struct {
	namespace  string
	components []string
}

var _ execution.ComponentIdentity = (*ContextIdentity)(nil)

// NewContextIdentity requires the configured Radius namespace and snapshots
// the shared fixed component list. It installs no receiver or routes.
func NewContextIdentity(namespace string) (*ContextIdentity, error) {
	if errs := validation.IsDNS1123Label(namespace); len(errs) != 0 {
		return nil, fmt.Errorf("data access identity requires a canonical Radius namespace: %v", errs)
	}
	return &ContextIdentity{namespace: namespace, components: slices.Clone(authz.Components)}, nil
}

// VerifiedComponent reads only the identity installed after authentication,
// never request headers, TLS fields or a previous authorization decision.
func (i *ContextIdentity) VerifiedComponent(ctx context.Context) (string, bool) {
	if i == nil || i.namespace == "" {
		return "", false
	}
	id, ok := authz.IdentityFromContext(ctx)
	if !ok || id.Namespace != i.namespace || !slices.Contains(i.components, id.Component) ||
		!execution.ValidComponentName(id.String()) {
		return "", false
	}
	return id.String(), true
}
