// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
)

// ComponentOwnership assigns resource types to one component in UCP's trusted
// startup configuration. A namespace owns every type in it; a resource type
// owns only that exact type. Ownership is never taken from a route URL, a
// hostname or a provider's own claim. A resource type registration only
// assigns the configured registered type owner (see WithRegisteredTypes) a
// type no entry here owns.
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
// The table is immutable after construction, so concurrent reads need no
// locking; a change takes a restart with new configuration. Types registered at
// runtime reach the registered type owner through WithRegisteredTypes.
type ConfiguredRouter struct {
	types      map[string]string
	namespaces map[string]string

	registeredOwner string
	registered      RegisteredTypeLookup
}

// RegisteredTypeLookup reports resource types and namespaces registered in UCP
// for default routing. *RegisteredTypes implements it.
type RegisteredTypeLookup interface {
	RegisteredType(ctx context.Context, resourceType string) (string, error)
	RegisteredNamespace(ctx context.Context, namespace string) (bool, error)
}

// A resource type registration never assigns a namespace with one of these
// prefixes, or one of the unregisterableNamespaces, even when the startup table
// leaves it unowned: UCP's own types, cloud provider types and the built-in
// Radius namespaces. authorization.NewCatalog rejects the same names.
var (
	unregisterableNamespacePrefixes = []string{reservedNamespacePrefix, "microsoft.", "aws."}
	unregisterableNamespaces        = []string{"radius.core", "applications.core"}
)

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

// WithRegisteredTypes returns a copy of r that assigns owner the resource types
// registered in UCP (as lookup reports them) that the startup table leaves
// unowned. Registration fills only gaps: it never overrides a static owner,
// never assigns a type in a namespace the table gives a namespace owner or an
// exact type to another component, and never assigns an unregisterable
// namespace. The owner comes from UCP's startup configuration, never from the
// registration. owner must be a canonical identity other than ucpComponent; the
// caller limits it to verified Radius component identities.
func (r *ConfiguredRouter) WithRegisteredTypes(ucpComponent, owner string, lookup RegisteredTypeLookup) (*ConfiguredRouter, error) {
	if r == nil {
		return nil, fmt.Errorf("component router is not configured")
	}
	if !model.ValidComponentName(owner) {
		return nil, fmt.Errorf("registered type owner %q is not a canonical <service>.<namespace>.svc name", owner)
	}
	if owner == ucpComponent {
		return nil, fmt.Errorf("UCP cannot own registered resource types")
	}
	if lookup == nil {
		return nil, fmt.Errorf("registered type owner %s requires a registration lookup", owner)
	}
	copied := *r
	copied.registeredOwner = owner
	copied.registered = lookup
	return &copied, nil
}

// RegisteredTypeOwner returns the component that owns registered resource
// types, or "" when registration assigns no ownership.
func (r *ConfiguredRouter) RegisteredTypeOwner() string {
	if r == nil {
		return ""
	}
	return r.registeredOwner
}

// ComponentFor returns the component that owns resourceType, or "" when the
// type is unowned or not a well-formed ASCII resource type. The startup table
// decides first; a type it leaves unowned belongs to the registered type owner
// only while UCP has it registered for default routing. A failed registration
// lookup returns an error, never an owner.
func (r *ConfiguredRouter) ComponentFor(ctx context.Context, resourceType string) (string, error) {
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
	namespace, rest, _ := strings.Cut(key, "/")
	if owner := r.namespaces[namespace]; owner != "" {
		return owner, nil
	}
	if strings.Contains(rest, "/") || !r.registrable(namespace) {
		return "", nil
	}
	registered, err := r.registered.RegisteredType(ctx, resourceType)
	if err != nil {
		return "", fmt.Errorf("look up registration of %q: %w", resourceType, err)
	}
	if registered == "" {
		return "", nil
	}
	return r.registeredOwner, nil
}

// RegisteredType returns resourceType's registered name when it is a registered
// top-level type the registered type owner owns, through registration or through
// a namespace the startup table gives it, and no exact entry names it. It
// returns "" otherwise.
func (r *ConfiguredRouter) RegisteredType(ctx context.Context, resourceType string) (string, error) {
	if r == nil || !ownedType.MatchString(resourceType) {
		return "", nil
	}
	key := asciiLower(resourceType)
	namespace, rest, _ := strings.Cut(key, "/")
	if owner := r.namespaces[namespace]; owner != "" && owner != r.registeredOwner {
		return "", nil
	}
	if _, static := r.types[key]; static || strings.Contains(rest, "/") || !r.registrable(namespace) {
		return "", nil
	}
	return r.registered.RegisteredType(ctx, resourceType)
}

// RegisteredNamespaceOwner returns the registered type owner when namespace has
// a type registered for default routing and registration may assign it, or ""
// otherwise. Operation statuses and results of such a namespace belong to that
// owner.
func (r *ConfiguredRouter) RegisteredNamespaceOwner(ctx context.Context, namespace string) (string, error) {
	if r == nil || !ownedNamespace.MatchString(namespace) {
		return "", nil
	}
	key := asciiLower(namespace)
	if r.namespaces[key] != "" || !r.registrable(key) {
		return "", nil
	}
	ok, err := r.registered.RegisteredNamespace(ctx, namespace)
	if err != nil || !ok {
		return "", err
	}
	return r.registeredOwner, nil
}

// registrable reports whether registration may assign a type in namespace, a
// lower-case namespace the startup table gives no namespace owner.
func (r *ConfiguredRouter) registrable(namespace string) bool {
	if r.registered == nil {
		return false
	}
	if slices.Contains(unregisterableNamespaces, namespace) {
		return false
	}
	for _, prefix := range unregisterableNamespacePrefixes {
		if strings.HasPrefix(namespace, prefix) {
			return false
		}
	}
	prefix := namespace + "/"
	for typ, owner := range r.types {
		if owner != r.registeredOwner && strings.HasPrefix(typ, prefix) {
			return false
		}
	}
	return true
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
