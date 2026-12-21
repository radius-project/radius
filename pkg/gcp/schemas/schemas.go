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

// Package schemas holds the schemas of the GCP resource types Radius deploys, one JSON file per type under types/,
// and the Go type UCP loads them into. Each file is a cloudresource.Schema plus an "api" block that tells UCP's
// generic GCP handler how to call the type's REST API.
package schemas

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

//go:embed types/*.json
var files embed.FS

// Schema is one GCP resource type's schema as UCP loads it.
type Schema struct {
	cloudresource.Schema

	// API says how UCP calls the type's REST API.
	API API `json:"api"`
}

// CreateTarget is where a create call goes.
type CreateTarget string

const (
	// CreateOnCollection sends the create to the collection path, as AIP-133 says, such as
	// POST v1/projects/p/locations/l/repositories?repositoryId=r. It is the default.
	CreateOnCollection CreateTarget = "collection"

	// CreateOnResource sends the create to the resource's own path, such as Pub/Sub's PUT v1/projects/p/topics/t.
	CreateOnResource CreateTarget = "resource"
)

// MaskLocation is where an update sends its field mask.
type MaskLocation string

const (
	// MaskInQuery sends the mask as the updateMask query parameter, as AIP-134 says. It is the default.
	MaskInQuery MaskLocation = "query"

	// MaskInBody sends the mask in the request body next to the resource, such as Pub/Sub's {topic, updateMask}.
	MaskInBody MaskLocation = "body"

	// MaskNone sends no mask: the API patches the fields the body sets, and a field set to null is cleared, such as
	// Cloud Storage.
	MaskNone MaskLocation = "none"
)

// OperationStyle is how an API reports a call that takes time.
type OperationStyle string

const (
	// OperationNone means every call finishes before it returns, such as Cloud Storage and Pub/Sub. It is the
	// default.
	OperationNone OperationStyle = "none"

	// OperationLongRunning means a call may return a google.longrunning.Operation, which UCP polls at its name
	// relative to the API's base path until done (AIP-151). A response that is not an Operation finished already.
	OperationLongRunning OperationStyle = "longrunning"
)

// API says how UCP calls a type's REST API. Paths are templates with {project}, {location}, and {name}: the project
// and location of the request's scope, and the resource's ID, the value of its name property.
type API struct {
	// Host is the API's host, such as pubsub.googleapis.com, or {location}-aiplatform.googleapis.com for a regional
	// host. UCP sends every call to https://{host}/{basePath}/..., or to its configured endpoint override.
	Host string `json:"host"`

	// BasePath is the path prefix of every call, such as v1 or storage/v1.
	BasePath string `json:"basePath"`

	// ResourcePath is the path of one resource relative to BasePath, such as projects/{project}/topics/{name} or
	// b/{name}. Read, update, and delete use it.
	ResourcePath string `json:"resourcePath"`

	// CollectionPath is the path of the type's collection relative to BasePath, such as
	// projects/{project}/locations/{location}/repositories or b. A create on the collection and List use it.
	CollectionPath string `json:"collectionPath,omitempty"`

	// FullName is true when the API's name field holds the full resource path, ResourcePath with its values, such as
	// projects/p/topics/t. UCP then shows the resource's ID in properties.name and the full path in properties.id,
	// which other resources reference, such as a Pub/Sub subscription's topic. When false, the name field holds the
	// ID itself, such as a bucket's name.
	FullName bool `json:"fullName,omitempty"`

	// Create says how a create is sent.
	Create CreateAPI `json:"create,omitempty"`

	// Update says how an update is sent.
	Update UpdateAPI `json:"update,omitempty"`

	// Operation is how the API reports a call that takes time. Empty means OperationNone.
	Operation OperationStyle `json:"operation,omitempty"`

	// WaitAfterCreate is how long after a create the API may still answer 404 to a read, for an eventually consistent
	// API such as Pub/Sub, as a Go duration such as 60s. UCP's worker keeps reading until the resource shows or the
	// time passes. Empty means the API shows a create as soon as it returns.
	WaitAfterCreate string `json:"waitAfterCreate,omitempty"`

	// ListField is the field of a list response that holds the resources, such as items or topics. Empty means the
	// type can't be listed.
	ListField string `json:"listField,omitempty"`
}

// CreateAPI says how a create is sent.
type CreateAPI struct {
	// Method is the HTTP method, POST or PUT. Empty means POST on the collection, and PUT on the resource.
	Method string `json:"method,omitempty"`

	// Target is where the create goes. Empty means CreateOnCollection.
	Target CreateTarget `json:"target,omitempty"`

	// IDParam is the query parameter that carries the resource's ID on a create on the collection, such as
	// repositoryId. Empty means the ID goes in the body's name field, such as Cloud Storage's
	// POST storage/v1/b?project=p with {"name": "b"}.
	IDParam string `json:"idParam,omitempty"`

	// Query are more query parameters of the create and of List, with templates as in paths, such as
	// {"project": "{project}"}.
	Query map[string]string `json:"query,omitempty"`
}

// UpdateAPI says how an update is sent.
type UpdateAPI struct {
	// Method is the HTTP method. Empty means PATCH.
	Method string `json:"method,omitempty"`

	// Mask is where the update sends its field mask. Empty means MaskInQuery.
	Mask MaskLocation `json:"mask,omitempty"`

	// BodyField, when set, wraps the resource in the request body under this field, such as topic for Pub/Sub's
	// {"topic": {...}, "updateMask": "labels"}.
	BodyField string `json:"bodyField,omitempty"`
}

// CreateWait returns WaitAfterCreate as a duration, or zero.
func (a API) CreateWait() time.Duration {
	d, _ := time.ParseDuration(a.WaitAfterCreate)
	return d
}

// Validate checks the schema and its api block.
func (s *Schema) Validate() error {
	if err := s.Schema.Validate(); err != nil {
		return err
	}
	a := s.API
	if a.Host == "" || a.ResourcePath == "" {
		return fmt.Errorf("the api block of %s needs host and resourcePath", s.TypeName)
	}
	if !strings.Contains(a.ResourcePath, "{name}") {
		return fmt.Errorf("the resourcePath of %s must hold {name}", s.TypeName)
	}
	switch a.Create.Target {
	case "", CreateOnCollection:
		if a.CollectionPath == "" {
			return fmt.Errorf("the api block of %s needs collectionPath to create on the collection", s.TypeName)
		}
	case CreateOnResource:
	default:
		return fmt.Errorf("the api block of %s has the unknown create target %q", s.TypeName, a.Create.Target)
	}
	switch a.Update.Mask {
	case "", MaskInQuery, MaskInBody, MaskNone:
	default:
		return fmt.Errorf("the api block of %s has the unknown mask location %q", s.TypeName, a.Update.Mask)
	}
	switch a.Operation {
	case "", OperationNone, OperationLongRunning:
	default:
		return fmt.Errorf("the api block of %s has the unknown operation style %q", s.TypeName, a.Operation)
	}
	if a.WaitAfterCreate != "" {
		if _, err := time.ParseDuration(a.WaitAfterCreate); err != nil {
			return fmt.Errorf("the waitAfterCreate of %s is not a duration: %w", s.TypeName, err)
		}
	}
	return nil
}

// Load reads the schemas built into Radius, keyed by type name in lower case.
func Load() (map[string]*Schema, error) {
	return LoadFS(files, "types")
}

// LoadFS reads every *.json file in dir of fsys as a Schema, keyed by type name in lower case.
func LoadFS(fsys fs.FS, dir string) (map[string]*Schema, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	out := map[string]*Schema{}
	for _, name := range names {
		data, err := fs.ReadFile(fsys, path.Join(dir, name))
		if err != nil {
			return nil, err
		}
		s := &Schema{}
		if err := json.Unmarshal(data, s); err != nil {
			return nil, fmt.Errorf("failed to read the GCP schema %s: %w", name, err)
		}
		if err := s.Validate(); err != nil {
			return nil, fmt.Errorf("invalid GCP schema %s: %w", name, err)
		}
		key := strings.ToLower(s.TypeName)
		if _, ok := out[key]; ok {
			return nil, fmt.Errorf("the GCP type %s has more than one schema", s.TypeName)
		}
		out[key] = s
	}
	return out, nil
}
