// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
)

// ComponentOwnership assigns resource types to one component in UCP's trusted
// startup configuration. A namespace owns every type in it; a resource type
// owns only that exact type. Ownership is never taken from a route URL, a
// hostname, a resource type registration or a provider's own claim.
type ComponentOwnership struct {
	// Component is the owner's canonical <service>.<namespace>.svc identity. The caller of
	// NewConfiguredRouter must limit it to verified Radius component identities.
	Component string `yaml:"component"`

	// Namespaces are resource provider namespaces, such as "Applications.Core".
	Namespaces []string `yaml:"namespaces,omitempty"`

	// ResourceTypes are exact resource types, such as "Applications.Core/containers".
	ResourceTypes []string `yaml:"resourceTypes,omitempty"`
}

// reservedNamespacePrefix covers UCP's own types: planes, resource groups,
// credentials and resource type registrations. No provider may own them.
const reservedNamespacePrefix = "system."

var (
	ownedNamespace = regexp.MustCompile(`^[A-Za-z](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)+$`)
	ownedType      = regexp.MustCompile(`^[A-Za-z](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)+(?:/[A-Za-z](?:[A-Za-z0-9-]*[A-Za-z0-9])?)+$`)
)

// ConfiguredRouter is the ComponentRouter over UCP's startup ownership table.
// It is immutable after construction, so concurrent reads need no locking; a
// change takes a restart with new configuration.
type ConfiguredRouter struct {
	types      map[string]string
	namespaces map[string]string
}

// NewConfiguredRouter validates owners and builds the router. ucpComponent is
// UCP's own canonical identity, which may not own anything. It checks only that
// each owner is canonical; the caller limits owners to verified Radius
// component identities (the fixed list of Radius components whose
// ServiceAccount tokens UCP accepts). Names match
// without regard to ASCII case, so two entries that differ only in case are an
// ambiguous duplicate. An exact type entry takes precedence over its
// namespace's entry; every other overlap is rejected. An empty table owns
// nothing.
func NewConfiguredRouter(ucpComponent string, owners []ComponentOwnership) (*ConfiguredRouter, error) {
	if !model.ValidComponentName(ucpComponent) {
		return nil, fmt.Errorf("component ownership requires UCP's canonical identity")
	}
	router := &ConfiguredRouter{types: map[string]string{}, namespaces: map[string]string{}}
	var errs []error
	for i, owner := range owners {
		if !model.ValidComponentName(owner.Component) {
			errs = append(errs, fmt.Errorf("componentOwners[%d]: component %q is not a canonical <service>.<namespace>.svc name", i, owner.Component))
			continue
		}
		if owner.Component == ucpComponent {
			errs = append(errs, fmt.Errorf("componentOwners[%d]: UCP cannot own resource types", i))
			continue
		}
		if len(owner.Namespaces) == 0 && len(owner.ResourceTypes) == 0 {
			errs = append(errs, fmt.Errorf("componentOwners[%d]: %s owns no namespaces or resource types", i, owner.Component))
		}
		for _, namespace := range owner.Namespaces {
			if err := router.add(router.namespaces, ownedNamespace, "namespace", namespace, owner.Component); err != nil {
				errs = append(errs, fmt.Errorf("componentOwners[%d]: %w", i, err))
			}
		}
		for _, resourceType := range owner.ResourceTypes {
			if err := router.add(router.types, ownedType, "resource type", resourceType, owner.Component); err != nil {
				errs = append(errs, fmt.Errorf("componentOwners[%d]: %w", i, err))
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return router, nil
}

func (r *ConfiguredRouter) add(table map[string]string, pattern *regexp.Regexp, kind, name, component string) error {
	if !pattern.MatchString(name) {
		return fmt.Errorf("%s %q is not a valid name", kind, name)
	}
	key := asciiLower(name)
	if strings.HasPrefix(key, reservedNamespacePrefix) {
		return fmt.Errorf("%s %q belongs to UCP", kind, name)
	}
	if existing, ok := table[key]; ok {
		return fmt.Errorf("%s %q is already owned by %s", kind, name, existing)
	}
	table[key] = component
	return nil
}

// ComponentFor returns the component that owns resourceType, or "" when the
// type is unowned or not a well-formed ASCII resource type.
func (r *ConfiguredRouter) ComponentFor(_ context.Context, resourceType string) (string, error) {
	if r == nil {
		return "", fmt.Errorf("component router is not configured")
	}
	if !ownedType.MatchString(resourceType) {
		return "", nil
	}
	key := asciiLower(resourceType)
	if owner, ok := r.types[key]; ok {
		return owner, nil
	}
	namespace, _, _ := strings.Cut(key, "/")
	return r.namespaces[namespace], nil
}

// asciiLower folds only ASCII letters. Names are validated as ASCII first, so
// Unicode case folding (for example the Kelvin sign to "k") cannot make two
// names collide.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
