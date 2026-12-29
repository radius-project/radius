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

package rest

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// Schema is one resource type of a cloud definition: a cloudresource.Schema plus an "api" block that says how the
// REST handler calls the type's API.
type Schema struct {
	cloudresource.Schema

	// API says how the handler calls the type's REST API.
	API API `json:"api"`
}

// CreateTarget is where a create call goes.
type CreateTarget string

const (
	// CreateOnCollection sends the create to the collection path, such as POST v1/projects/p/repositories?id=r. It is
	// the default.
	CreateOnCollection CreateTarget = "collection"

	// CreateOnResource sends the create to the resource's own path, such as PUT v2/project/p/region/r/bucket/b.
	CreateOnResource CreateTarget = "resource"
)

// MaskLocation is where an update sends its field mask.
type MaskLocation string

const (
	// MaskInQuery sends the mask as the updateMask query parameter. It is the default.
	MaskInQuery MaskLocation = "query"

	// MaskInBody sends the mask in the request body next to the resource.
	MaskInBody MaskLocation = "body"

	// MaskNone sends no mask: the body is a JSON merge patch of the changed fields.
	MaskNone MaskLocation = "none"
)

// OperationStyle is how an API reports a call that takes time.
type OperationStyle string

const (
	// OperationNone means every call finishes before it returns. It is the default.
	OperationNone OperationStyle = "none"

	// OperationLongRunning means a call may return an operation resource, {name, done, error, response}, which the
	// handler polls at its name relative to the base path (Google's AIP-151).
	OperationLongRunning OperationStyle = "longrunning"

	// OperationStatus means a call returns at once, and the resource shows its progress in a status field the handler
	// reads, such as state: CREATING, then CREATE_SUCCEEDED.
	OperationStatus OperationStyle = "status"
)

// API says how the handler calls a type's REST API. Paths are templates with the scope's values by singular segment
// type, such as {project} and {region}, and {name}, the resource's identifier.
type API struct {
	// Host is the API's host, such as storage.googleapis.com. Calls go to https://{host}/{basePath}/..., or
	// to the provider's endpoint override.
	Host string `json:"host"`

	// BasePath is the path prefix of every call, such as v1.
	BasePath string `json:"basePath,omitempty"`

	// ResourcePath is the path of one resource relative to BasePath. Read, update, and delete use it.
	ResourcePath string `json:"resourcePath"`

	// CollectionPath is the path of the collection relative to BasePath. A create on the collection and List use it.
	CollectionPath string `json:"collectionPath,omitempty"`

	// FullName is true when the API's name field holds the full resource path, such as projects/p/topics/t. The
	// handler then shows the identifier in properties.name and the full path in properties.id.
	FullName bool `json:"fullName,omitempty"`

	// NameField is the field of the API's resource that holds the identifier. Default name. The handler shows it in
	// the property the primary identifier names.
	NameField string `json:"nameField,omitempty"`

	// ResponseField, when set, is the field of a read response that holds the resource, such as bucket for
	// {"bucket": {...}, "project": "p"}.
	ResponseField string `json:"responseField,omitempty"`

	// Create says how a create is sent.
	Create CreateAPI `json:"create,omitempty"`

	// Update says how an update is sent.
	Update UpdateAPI `json:"update,omitempty"`

	// Operation is how the API reports a call that takes time. Empty means OperationNone.
	Operation OperationStyle `json:"operation,omitempty"`

	// Status configures OperationStatus.
	Status *StatusAPI `json:"status,omitempty"`

	// LongRunning configures OperationLongRunning for an operation resource that isn't {name, done, error,
	// response}. Empty means that shape.
	LongRunning *LongRunningAPI `json:"longRunning,omitempty"`

	// WaitAfterCreate is how long after a create the API may still answer 404 to a read, as a Go duration.
	WaitAfterCreate string `json:"waitAfterCreate,omitempty"`

	// ListField is the field of a list response that holds the resources. Empty means the type can't be listed.
	ListField string `json:"listField,omitempty"`
}

// CreateAPI says how a create is sent.
type CreateAPI struct {
	// Method is the HTTP method. Empty means POST on the collection, and PUT on the resource.
	Method string `json:"method,omitempty"`

	// Target is where the create goes. Empty means CreateOnCollection.
	Target CreateTarget `json:"target,omitempty"`

	// IDParam is the query parameter that carries the identifier on a create on the collection. Empty means the
	// identifier goes in the body's name field.
	IDParam string `json:"idParam,omitempty"`

	// NoBody is true when the create sends no body, for an API whose path names the resource and takes no body.
	NoBody bool `json:"noBody,omitempty"`

	// QueryProperties are properties the create sends as query parameters rather than in the body, such as an
	// option the API takes only on create.
	QueryProperties []string `json:"queryProperties,omitempty"`

	// Query are more query parameters of the create and of List, with templates as in paths.
	Query map[string]string `json:"query,omitempty"`
}

// UpdateAPI says how an update is sent.
type UpdateAPI struct {
	// Method is the HTTP method. Empty means PATCH.
	Method string `json:"method,omitempty"`

	// Mask is where the update sends its field mask. Empty means MaskInQuery.
	Mask MaskLocation `json:"mask,omitempty"`

	// BodyField, when set, wraps the resource in the request body under this field.
	BodyField string `json:"bodyField,omitempty"`
}

// StatusAPI says where a resource shows the progress of an operation.
type StatusAPI struct {
	// Field is the resource's status field, such as state.
	Field string `json:"field"`

	// Succeeded are the values that mean the last operation succeeded, such as CREATE_SUCCEEDED.
	Succeeded []string `json:"succeeded"`

	// Failed are the values that mean it failed, such as CREATE_FAILED.
	Failed []string `json:"failed,omitempty"`

	// ErrorField, when set, is the field with the reason of a failure.
	ErrorField string `json:"errorField,omitempty"`
}

// LongRunningAPI says how to read an operation resource that reports progress in a status field, such as Cloud SQL's
// and Compute Engine's {name, status: PENDING|RUNNING|DONE, selfLink, error: {errors: [...]}}.
type LongRunningAPI struct {
	// StatusField is the operation's field that says how far it got, such as status.
	StatusField string `json:"statusField"`

	// DoneValue is the StatusField value of a finished operation, such as DONE. A finished operation failed when it
	// has errors.
	DoneValue string `json:"doneValue"`

	// LinkField, when set, is the operation's field with its full URL, such as selfLink. The handler polls that URL's
	// path. Empty means it polls the operation's name relative to the base path.
	LinkField string `json:"linkField,omitempty"`

	// ErrorsField is the dotted path of a failed operation's errors, such as error.errors: a list of {code,
	// message}, or one status {code, message}. Default error.
	ErrorsField string `json:"errorsField,omitempty"`
}

// CreateWait returns WaitAfterCreate as a duration, or zero.
func (a API) CreateWait() time.Duration {
	d, _ := time.ParseDuration(a.WaitAfterCreate)
	return d
}

// nameField returns the field that holds the identifier.
func (a API) nameField() string {
	if a.NameField == "" {
		return "name"
	}
	return a.NameField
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
	if a.LongRunning != nil && (a.Operation != OperationLongRunning || a.LongRunning.StatusField == "" || a.LongRunning.DoneValue == "") {
		return fmt.Errorf("the api block of %s needs operation longrunning, and longRunning.statusField and longRunning.doneValue", s.TypeName)
	}
	switch a.Operation {
	case "", OperationNone, OperationLongRunning:
	case OperationStatus:
		if a.Status == nil || a.Status.Field == "" || len(a.Status.Succeeded) == 0 {
			return fmt.Errorf("the api block of %s needs status.field and status.succeeded for the status operation style", s.TypeName)
		}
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

// LoadDir reads every *.json file in dir as a Schema.
func LoadDir(dir string) (map[string]*Schema, error) {
	return LoadFS(os.DirFS(dir), ".")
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
			return nil, fmt.Errorf("failed to read the schema %s: %w", name, err)
		}
		if err := s.Validate(); err != nil {
			return nil, fmt.Errorf("invalid schema %s: %w", name, err)
		}
		key := strings.ToLower(s.TypeName)
		if _, ok := out[key]; ok {
			return nil, fmt.Errorf("the type %s has more than one schema", s.TypeName)
		}
		out[key] = s
	}
	return out, nil
}
