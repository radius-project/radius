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

package cloudresource

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Type is a resource type a plane serves: its schema and the handler that calls the cloud.
type Type struct {
	Schema  *Schema
	Handler Handler
}

// Registry holds the types a plane serves, by type name ignoring case. A lazy registry loads a type when it is first
// asked for, so a plane with a thousand types holds only the ones in use.
type Registry struct {
	mu    sync.Mutex
	types map[string]*Type
	load  func(ctx context.Context, typeName string) (*Type, error)
}

// NewLazyRegistry creates a Registry that loads each type with load when it's first asked for. load returns nil and no
// error for a type the plane doesn't serve.
func NewLazyRegistry(load func(ctx context.Context, typeName string) (*Type, error)) *Registry {
	return &Registry{types: map[string]*Type{}, load: load}
}

func validType(t *Type) error {
	if t == nil || t.Schema == nil || t.Handler == nil {
		return fmt.Errorf("a type needs a schema and a handler")
	}
	if err := t.Schema.Validate(); err != nil {
		return err
	}
	if !strings.EqualFold(t.Schema.TypeName, t.Handler.TypeName()) {
		return fmt.Errorf("the handler for %s serves %s", t.Schema.TypeName, t.Handler.TypeName())
	}
	return nil
}

// NewRegistry creates a Registry. Each type needs a valid schema and a handler for the same type name.
func NewRegistry(types ...*Type) (*Registry, error) {
	r := &Registry{types: map[string]*Type{}}
	for _, t := range types {
		if err := validType(t); err != nil {
			return nil, err
		}
		key := strings.ToLower(t.Schema.TypeName)
		if _, ok := r.types[key]; ok {
			return nil, fmt.Errorf("the type %s is registered twice", t.Schema.TypeName)
		}
		r.types[key] = t
	}
	return r, nil
}

// Get returns the type with the name, ignoring case, or nil.
func (r *Registry) Get(typeName string) *Type {
	t, _ := r.Lookup(context.Background(), typeName)
	return t
}

// Lookup returns the type with the name, ignoring case, or nil when the plane doesn't serve it. It returns an error
// when a lazy registry fails to load the type, such as when the database is unavailable.
func (r *Registry) Lookup(ctx context.Context, typeName string) (*Type, error) {
	if r == nil {
		return nil, nil
	}
	key := strings.ToLower(typeName)
	r.mu.Lock()
	t, ok := r.types[key]
	r.mu.Unlock()
	if ok || r.load == nil {
		return t, nil
	}
	t, err := r.load(ctx, typeName)
	if err != nil || t == nil {
		return nil, err
	}
	if err := validType(t); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.types[key]; ok {
		return existing, nil
	}
	r.types[key] = t
	return t, nil
}

// Plane describes a cloud plane to the core: its scope and the types it serves.
type Plane struct {
	// Type is the plane type, such as gcp, and DisplayName how messages name the cloud, such as GCP.
	Type        string
	DisplayName string

	// ScopeSegments are the scope segment types after the plane, in order, such as projects and locations.
	ScopeSegments []string

	// Registry holds the types the plane serves.
	Registry *Registry

	// FingerprintKey returns the key for fingerprints of write-only values, or an error when it isn't available. A
	// deploy that sets no write-only value doesn't need it.
	FingerprintKey func() (*FingerprintKey, error)
}

// OperationType is the async operation type every cloud plane's resource operations are queued under. One worker
// serves them all, and finds the plane by the resource ID, so a cloud installed while UCP runs needs no new worker.
const OperationType = "CLOUDRESOURCE"

// OperationType returns the async operation type the plane's resource operations are queued under.
func (p *Plane) OperationType() string {
	return OperationType
}
