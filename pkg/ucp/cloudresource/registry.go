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
	"fmt"
	"strings"
)

// Type is a resource type a plane serves: its schema and the handler that calls the cloud.
type Type struct {
	Schema  *Schema
	Handler Handler
}

// Registry holds the types a plane serves, by type name ignoring case.
type Registry struct {
	types map[string]*Type
}

// NewRegistry creates a Registry. Each type needs a valid schema and a handler for the same type name.
func NewRegistry(types ...*Type) (*Registry, error) {
	r := &Registry{types: map[string]*Type{}}
	for _, t := range types {
		if t == nil || t.Schema == nil || t.Handler == nil {
			return nil, fmt.Errorf("a type needs a schema and a handler")
		}
		if err := t.Schema.Validate(); err != nil {
			return nil, err
		}
		if !strings.EqualFold(t.Schema.TypeName, t.Handler.TypeName()) {
			return nil, fmt.Errorf("the handler for %s serves %s", t.Schema.TypeName, t.Handler.TypeName())
		}
		if name := engineOnlyInterface(t.Handler); name != "" {
			return nil, fmt.Errorf("the handler for %s implements %s, which only the AWS engine calls", t.Schema.TypeName, name)
		}
		key := strings.ToLower(t.Schema.TypeName)
		if _, ok := r.types[key]; ok {
			return nil, fmt.Errorf("the type %s is registered twice", t.Schema.TypeName)
		}
		r.types[key] = t
	}
	return r, nil
}

// engineOnlyInterface returns the name of an optional interface h implements that the core engine doesn't call, or "".
func engineOnlyInterface(h Handler) string {
	switch h.(type) {
	case IdentifierEncoder:
		return "IdentifierEncoder"
	case Cleaner:
		return "Cleaner"
	case RecordReader:
		return "RecordReader"
	case IdentifierResolver:
		return "IdentifierResolver"
	}
	return ""
}

// Get returns the type with the name, ignoring case, or nil.
func (r *Registry) Get(typeName string) *Type {
	if r == nil {
		return nil
	}
	return r.types[strings.ToLower(typeName)]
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

// OperationType is the async operation type the plane's resource operations are queued under, such as GCPRESOURCE.
// The frontend queues PUT and DELETE operations under it, and the worker is registered under it.
func (p *Plane) OperationType() string {
	return strings.ToUpper(p.Type) + "RESOURCE"
}
