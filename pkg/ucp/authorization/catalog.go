// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package authorization implements user-facing Radius RBAC policy, verified
// caller identity, and policy runtime lifecycle. Request enforcement and internal
// component authorization remain separate boundaries.
package authorization

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/ucp/authorization/internal/cataloggen"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

//go:embed catalog_generated.json
var releaseCatalog []byte

const (
	// ApplicationResources is the opt-in permission set for application developers.
	ApplicationResources = "applicationResources"
	// JoinPermissionSet is required to set or change a registration's permissionSets.
	JoinPermissionSet = "System.Resources/resourceProviders/resourceTypes/joinPermissionSet/action"
)

var resourceTypePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.-]*[.][A-Za-z0-9.-]+/[A-Za-z][A-Za-z0-9-]*(/[A-Za-z][A-Za-z0-9-]*)*$`)
var actionPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// reservedActions are semantic permission names. A callable action must never
// share a key with permission to reference or use another resource.
var reservedActions = []string{"read", "write", "delete", "connect", "use", "joinPermissionSet"}

func isReservedAction(action string) bool {
	return containsFold(reservedActions, action)
}

// Registration is a trusted resource type registration, not a caller assertion.
// Actions enter the catalog but never enter applicationResources or custom roles.
// Actions must not reuse reserved semantic names such as connect or use.
type Registration struct {
	Type           string
	Actions        []string
	PermissionSets []string
}

// Catalog is an immutable release catalog plus a snapshot of registered types.
// WithRegisteredTypes adds types registered later at runtime.
type Catalog struct {
	permissions        map[string]string
	application        map[string]bool
	registered         map[string]bool
	builtInConnections map[string]bool
	roles              map[string][]string

	runtime RegisteredTypes
}

// RegisteredTypes reports resource types registered at runtime. RegisteredType
// returns resourceType's registered name, or "" when it is not registered.
type RegisteredTypes interface {
	RegisteredType(ctx context.Context, resourceType string) (string, error)
}

// registeredTypeLookupTimeout bounds one runtime registration lookup.
const registeredTypeLookupTimeout = 5 * time.Second

// runtimeOperations are the permissions every registered type has. Runtime
// registrations add no custom actions or permission sets.
var runtimeOperations = []string{"read", "write", "delete", "connect/action"}

// NewCatalog validates registrations and creates a catalog snapshot.
func NewCatalog(registrations []Registration) (*Catalog, error) {
	var generated cataloggen.Catalog
	if err := json.Unmarshal(releaseCatalog, &generated); err != nil {
		return nil, fmt.Errorf("decode release catalog: %w", err)
	}
	catalog := &Catalog{
		permissions:        map[string]string{},
		application:        map[string]bool{},
		registered:         map[string]bool{},
		builtInConnections: map[string]bool{},
		roles:              generated.Roles,
	}
	for _, permission := range generated.Permissions {
		catalog.permissions[strings.ToLower(permission)] = permission
		if typ, ok := strings.CutSuffix(strings.ToLower(permission), "/connect/action"); ok {
			catalog.builtInConnections[typ] = true
		}
	}
	for _, registration := range registrations {
		typ := strings.ToLower(registration.Type)
		if !registrableType(registration.Type) {
			return nil, fmt.Errorf("invalid registered resource type %q", registration.Type)
		}
		if catalog.registered[typ] {
			return nil, fmt.Errorf("duplicate registration %q", registration.Type)
		}
		catalog.registered[typ] = true
		for _, set := range registration.PermissionSets {
			if set != ApplicationResources {
				return nil, fmt.Errorf("unknown permission set %q", set)
			}
			catalog.application[typ] = true
		}
		for _, op := range runtimeOperations {
			permission := registration.Type + "/" + op
			catalog.permissions[strings.ToLower(permission)] = permission
		}
		for _, action := range registration.Actions {
			if !actionPattern.MatchString(action) || isReservedAction(action) {
				return nil, fmt.Errorf("invalid registered action %q", action)
			}
			permission := registration.Type + "/" + action + "/action"
			catalog.permissions[strings.ToLower(permission)] = permission
		}
	}
	return catalog, nil
}

// registrableType reports whether typ may be registered: a well-formed type
// outside UCP's own, the cloud provider and the built-in Radius namespaces.
func registrableType(typ string) bool {
	lower := strings.ToLower(typ)
	return resourceTypePattern.MatchString(typ) &&
		!strings.HasPrefix(lower, "system.") && !strings.HasPrefix(lower, "microsoft.") &&
		!strings.HasPrefix(lower, "aws.") && !strings.HasPrefix(lower, "radius.core/") &&
		!strings.HasPrefix(lower, "applications.core/")
}

// WithRegisteredTypes returns a copy of c that also knows the read, write,
// delete and connect permissions of each top-level type runtime reports as
// registered. A runtime type never replaces or extends a type c already knows,
// and a failed lookup leaves the permission unknown. Permissions lists only c's
// own permissions.
func (c *Catalog) WithRegisteredTypes(runtime RegisteredTypes) *Catalog {
	copied := *c
	copied.runtime = runtime
	return &copied
}

// lookup returns permission's canonical name, or false when it is unknown. A
// failed runtime registration lookup returns an error wrapping
// ErrAuthorizationUnavailable rather than reporting the permission unknown.
func (c *Catalog) lookup(permission string) (string, bool, error) {
	if strings.ContainsAny(permission, "*?") {
		return "", false, nil
	}
	lower := strings.ToLower(permission)
	if canonical, ok := c.permissions[lower]; ok {
		return canonical, true, nil
	}
	typ, operation, ok := c.runtimeType(lower)
	if !ok {
		return "", false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), registeredTypeLookupTimeout)
	defer cancel()
	registered, err := c.runtime.RegisteredType(ctx, typ)
	if err != nil {
		return "", false, fmt.Errorf("%w: look up registration of %q: %w", ErrAuthorizationUnavailable, typ, err)
	}
	if registered == "" || !strings.EqualFold(registered, typ) {
		return "", false, nil
	}
	return registered + "/" + operation, true, nil
}

// runtimeType splits permission into a top-level type c does not know and one
// of the runtimeOperations, or returns false.
func (c *Catalog) runtimeType(permission string) (string, string, bool) {
	if c.runtime == nil {
		return "", "", false
	}
	for _, operation := range runtimeOperations {
		typ, ok := strings.CutSuffix(permission, "/"+operation)
		if !ok {
			continue
		}
		namespace, name, _ := strings.Cut(typ, "/")
		if namespace == "" || name == "" || strings.Contains(name, "/") || !registrableType(typ) || c.knowsType(typ) {
			return "", "", false
		}
		return typ, operation, true
	}
	return "", "", false
}

// knowsType reports whether c has any permission for typ, so a runtime
// registration cannot add to or shadow it.
func (c *Catalog) knowsType(typ string) bool {
	lower := strings.ToLower(typ)
	if c.registered[lower] || c.builtInConnections[lower] {
		return true
	}
	for _, operation := range runtimeOperations {
		if _, ok := c.permissions[lower+"/"+operation]; ok {
			return true
		}
	}
	return false
}

// isRegistered reports whether typ, a lower-case type, is registered in c's
// snapshot or at runtime.
func (c *Catalog) isRegistered(typ string) (bool, error) {
	if c.registered[typ] {
		return true, nil
	}
	_, ok, err := c.lookup(typ + "/read")
	return ok && !c.knowsType(typ), err
}

// Permissions returns a sorted copy, suitable for catalog inspection.
func (c *Catalog) Permissions() []string {
	result := make([]string, 0, len(c.permissions))
	for _, permission := range c.permissions {
		result = append(result, permission)
	}
	slices.Sort(result)
	return result
}

// ValidatePermissions rejects unknown permissions and wildcards. An error
// wrapping ErrAuthorizationUnavailable means a permission could not be checked.
func (c *Catalog) ValidatePermissions(permissions []string) error {
	if len(permissions) == 0 {
		return fmt.Errorf("permissions must not be empty")
	}
	for _, permission := range permissions {
		if _, ok, err := c.lookup(permission); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("UnknownPermission: %q", permission)
		}
	}
	return nil
}

// PermissionSetChecks returns the additional registration permission when
// permissionSets is supplied on create, or changed on update. The normal
// registration write permission is independently required.
func PermissionSetChecks(target string, before, after []string, creating bool) ([]Check, error) {
	scope, err := canonicalTarget(target)
	if err != nil {
		return nil, err
	}
	id, err := resources.Parse(scope)
	if err != nil || !strings.EqualFold(id.Type(), "System.Resources/resourceProviders/resourceTypes") ||
		strings.Contains(scope, "/resourcegroups/") {
		return nil, fmt.Errorf("permissionSets require a plane-scoped resource type registration")
	}
	for _, set := range after {
		if set != ApplicationResources {
			return nil, fmt.Errorf("unknown permission set %q", set)
		}
	}
	oldSets, newSets := slices.Clone(before), slices.Clone(after)
	slices.Sort(oldSets)
	slices.Sort(newSets)
	if creating && after != nil || !creating && !slices.Equal(slices.Compact(oldSets), slices.Compact(newSets)) {
		return []Check{{Permission: JoinPermissionSet, Target: scope}}, nil
	}
	return nil, nil
}
