// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// RegisteredTypeTTL is how long RegisteredTypes reuses a positive type or namespace lookup. A type
// is usable as soon as it is registered, because a miss is never cached; deleting a registration or
// giving its provider an explicit address stops ownership within this interval.
const RegisteredTypeTTL = 10 * time.Second

// radiusPlaneType is the plane type a resource type registration lives under.
const radiusPlaneType = "radius"

// RegisteredTypes reads resource type registrations from UCP's own database. A type is
// registered for default routing when, in some Radius plane, its
// System.Resources/resourceProviders/{namespace}/resourceTypes/{type} record exists and the
// provider's global location lists the type without an address, and no Radius plane gives the
// provider's location an explicit address. That is the rule UCP's proxy uses to send a request to
// routing.defaultDownstreamEndpoint, so the lookup never reports a type UCP would route
// elsewhere. Records are written only through UCP's resource provider API; components cannot write
// System.* records through data access.
type RegisteredTypes struct {
	db  database.Client
	now func() time.Time

	mu         sync.Mutex
	types      map[string]registeredEntry
	namespaces map[string]time.Time
}

type registeredEntry struct {
	canonical string
	expires   time.Time
}

// NewRegisteredTypes returns a lookup over db, UCP's own database.
func NewRegisteredTypes(db database.Client, now func() time.Time) (*RegisteredTypes, error) {
	if db == nil || now == nil {
		return nil, errors.New("registered types require UCP's database and a clock")
	}
	return &RegisteredTypes{db: db, now: now, types: map[string]registeredEntry{}, namespaces: map[string]time.Time{}}, nil
}

// RegisteredType returns resourceType's registered name, such as "Contoso.Example/widgets", when
// it is registered for default routing, or "" when it is not. resourceType must be an exact
// <namespace>/<type> name; nested and operation types are never registered.
func (r *RegisteredTypes) RegisteredType(ctx context.Context, resourceType string) (string, error) {
	if r == nil {
		return "", nil
	}
	namespace, name, ok := strings.Cut(resourceType, "/")
	if !ok || namespace == "" || name == "" || strings.Contains(name, "/") {
		return "", nil
	}
	key := asciiLower(resourceType)
	r.mu.Lock()
	entry, cached := r.types[key]
	r.mu.Unlock()
	if cached && r.now().Before(entry.expires) {
		return entry.canonical, nil
	}

	canonical, err := r.lookup(ctx, namespace, func(location *datamodel.Location) (string, bool) {
		for registered := range location.Properties.ResourceTypes {
			if strings.EqualFold(registered, name) {
				return registered, true
			}
		}
		return "", false
	}, name)
	if err != nil || canonical == "" {
		r.mu.Lock()
		delete(r.types, key)
		r.mu.Unlock()
		return "", err
	}
	r.mu.Lock()
	r.types[key] = registeredEntry{canonical: canonical, expires: r.now().Add(RegisteredTypeTTL)}
	r.mu.Unlock()
	return canonical, nil
}

// RegisteredNamespace reports whether namespace has at least one resource type registered for
// default routing. Operation statuses and results of such a namespace belong to the component that
// serves the default downstream. Like RegisteredType, it caches only a positive result.
func (r *RegisteredTypes) RegisteredNamespace(ctx context.Context, namespace string) (bool, error) {
	if r == nil || namespace == "" || strings.Contains(namespace, "/") {
		return false, nil
	}
	key := asciiLower(namespace)
	r.mu.Lock()
	expires, cached := r.namespaces[key]
	r.mu.Unlock()
	if cached && r.now().Before(expires) {
		return true, nil
	}

	canonical, err := r.lookup(ctx, namespace, func(location *datamodel.Location) (string, bool) {
		for registered := range location.Properties.ResourceTypes {
			return registered, true
		}
		return "", false
	}, "")
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil || canonical == "" {
		delete(r.namespaces, key)
		return false, err
	}
	r.namespaces[key] = r.now().Add(RegisteredTypeTTL)
	return true, nil
}

// lookup returns the canonical "<namespace>/<type>" name the first default-routed match in a
// Radius plane yields, or "" when no plane matches or any plane routes the provider to an explicit
// address. With name empty, the type record is not read.
func (r *RegisteredTypes) lookup(ctx context.Context, namespace string, match func(*datamodel.Location) (string, bool), name string) (string, error) {
	planes, err := r.db.Query(ctx, database.Query{
		RootScope:    resources.SegmentSeparator + resources.PlanesSegment,
		IsScopeQuery: true,
		ResourceType: radiusPlaneType,
	})
	if err != nil {
		return "", fmt.Errorf("list radius planes: %w", err)
	}
	found := ""
	for _, plane := range planes.Items {
		provider := plane.ID + "/providers/" + datamodel.ResourceProviderResourceType + "/" + namespace
		location, err := database.GetResource[datamodel.Location](ctx, r.db, provider+"/"+datamodel.LocationUnqualifiedResourceType+"/"+v1.LocationGlobal)
		if errors.Is(err, &database.ErrNotFound{}) {
			continue
		} else if err != nil {
			return "", fmt.Errorf("read resource provider location %q: %w", namespace, err)
		}
		if location.Properties.Address != nil {
			// Another plane routes this provider to an explicit address, which no Radius component serves.
			return "", nil
		}
		registered, ok := match(location)
		if !ok || found != "" {
			continue
		}
		if name != "" {
			typeRecord, err := database.GetResource[datamodel.ResourceType](ctx, r.db, provider+"/"+datamodel.ResourceTypeResourceUnqualifiedResourceType+"/"+name)
			if errors.Is(err, &database.ErrNotFound{}) {
				continue
			} else if err != nil {
				return "", fmt.Errorf("read resource type %q: %w", namespace+"/"+name, err)
			}
			if parsed, err := resources.ParseResource(typeRecord.ID); err == nil {
				// The record's ID keeps the casing it was registered with.
				segments := parsed.TypeSegments()
				if n := len(segments); n >= 2 && strings.EqualFold(segments[n-1].Name, name) && strings.EqualFold(segments[n-2].Name, namespace) {
					found = segments[n-2].Name + "/" + segments[n-1].Name
					continue
				}
			}
		}
		found = namespace + "/" + registered
	}
	return found, nil
}
