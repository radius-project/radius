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

// Schema is one resource type of a plugin: a cloudresource.Schema plus an "api" block that says how the
// REST handler calls the type's API.
type Schema struct {
	cloudresource.Schema

	// API says how the handler calls the type's REST API.
	API API `json:"api"`

	// NotSecretProperties are fields that look like they hold a secret, by name or description, and that the cloud's
	// documentation says don't, such as a reference to a Secret Manager secret. rad cloud test doesn't ask about them.
	NotSecretProperties []string `json:"notSecretProperties,omitempty"`

	// Permanent is why creating a resource of the type, or turning it on, can't be undone, such as a commitment that the
	// cloud keeps until it ends. rad cloud test --live refuses the type without --allow-permanent. A type that Radius
	// doesn't delete, because the API has no delete, is permanent without it.
	Permanent string `json:"permanent,omitempty"`
}

// PermanentReason returns why creating a resource of the type can't be undone, or "" when a delete undoes it.
func (s *Schema) PermanentReason() string {
	action := s.OnDeleteAction()
	if s.Permanent == "" && action != cloudresource.OnDeleteDelete && action != cloudresource.OnDeleteReset {
		return "Radius can't delete it, so it stays in the cloud."
	}
	return s.Permanent
}

// CreateTarget is where a create call goes.
type CreateTarget string

const (
	// CreateOnCollection sends the create to the collection path, such as POST v1/projects/p/repositories?id=r. It is
	// the default.
	CreateOnCollection CreateTarget = "collection"

	// CreateOnResource sends the create to the resource's own path, such as PUT v2/project/p/region/r/bucket/b.
	CreateOnResource CreateTarget = "resource"

	// CreateNever means the resource always exists, such as a project's settings, so a deploy only updates it. When the
	// cloud has none until the first update, the update makes it.
	CreateNever CreateTarget = "never"
)

// MaskLocation is where an update sends its field mask.
type MaskLocation string

const (
	// MaskInQuery sends the mask as the updateMask query parameter. It is the default.
	MaskInQuery MaskLocation = "query"

	// MaskInBody sends the mask in the request body next to the resource.
	MaskInBody MaskLocation = "body"

	// MaskNone sends no mask: the body is a JSON merge patch (RFC 7396) of the changed fields, for an API that merges
	// objects, such as one that takes application/merge-patch+json.
	MaskNone MaskLocation = "none"

	// MaskFields sends no mask, and each changed top-level field whole, for an API whose PATCH replaces each field it
	// gets. A field the template no longer sets is null. It is the safe choice when an API doesn't say how it merges:
	// a merge patch to such an API would drop the other keys of a map that changed.
	MaskFields MaskLocation = "fields"

	// MaskWhole sends no mask and the whole resource, for a PUT, and for an API whose PATCH replaces every field it gets.
	MaskWhole MaskLocation = "whole"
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

	// GlobalHost, when set, is the host of the resources in the global location or in none, for an API whose Host has
	// a location, such as {location}-aiplatform.googleapis.com.
	GlobalHost string `json:"globalHost,omitempty"`

	// BasePath is the path prefix of every call, such as v1.
	BasePath string `json:"basePath,omitempty"`

	// ResourcePath is the path of one resource relative to BasePath. Read, update, and delete use it.
	ResourcePath string `json:"resourcePath"`

	// CollectionPath is the path of the collection relative to BasePath. A create on the collection and List use it.
	CollectionPath string `json:"collectionPath,omitempty"`

	// FullName is true when the API's name field holds the full resource path, such as projects/p/topics/t. The
	// handler then shows the identifier in properties.name and the full path in properties.id.
	FullName bool `json:"fullName,omitempty"`

	// NameField is the field of the API's resource that holds its own name, such as clusterName, or a dotted path,
	// such as datasetReference.datasetId. Default name. The handler shows it in the last property of the primary
	// identifier.
	NameField string `json:"nameField,omitempty"`

	// Body are more fields of the API's resource that repeat its path, by dotted path, with templates as in paths,
	// such as datasetReference.projectId: "{project}". The handler sends them, so a template doesn't set them.
	Body map[string]string `json:"body,omitempty"`

	// ResponseField, when set, is the field of a read response that holds the resource, such as bucket for
	// {"bucket": {...}, "project": "p"}.
	ResponseField string `json:"responseField,omitempty"`

	// Create says how a create is sent.
	Create CreateAPI `json:"create,omitempty"`

	// Update says how an update is sent.
	Update UpdateAPI `json:"update,omitempty"`

	// Read, when set, is how the resource is read. Empty means GET on ResourcePath.
	Read *CallAPI `json:"read,omitempty"`

	// Delete, when set, is how the resource is deleted. Empty means DELETE on ResourcePath.
	Delete *CallAPI `json:"delete,omitempty"`

	// Gone says how a read shows a resource that no longer exists, for an API that keeps returning it, such as a
	// disabled service or a deleted role.
	Gone *GoneAPI `json:"gone,omitempty"`

	// Operation is how the API reports a call that takes time. Empty means OperationNone.
	Operation OperationStyle `json:"operation,omitempty"`

	// Status configures OperationStatus.
	Status *StatusAPI `json:"status,omitempty"`

	// LongRunning configures OperationLongRunning for an operation resource that isn't {name, done, error,
	// response}. Empty means that shape.
	LongRunning *LongRunningAPI `json:"longRunning,omitempty"`

	// WaitAfterCreate is how long after a create the API may still answer 404 to a read, as a Go duration. Empty means a
	// minute.
	WaitAfterCreate string `json:"waitAfterCreate,omitempty"`

	// ListField is the field of a list response that holds the resources. Empty means the type can't be listed.
	ListField string `json:"listField,omitempty"`

	// Paging is how a list response pages. Empty means Google's pageToken and nextPageToken.
	Paging *PagingAPI `json:"paging,omitempty"`

	// RequestIDParam, when set, is the query parameter that carries a write's idempotency key, such as Compute
	// Engine's requestId. Every attempt of a write sends the same key, so the cloud applies it once.
	RequestIDParam string `json:"requestIdParam,omitempty"`

	// Busy are the errors that mean another operation on the resource is in progress, such as Cloud SQL's 409
	// operationInProgress. The handler waits and sends the call again with the same key, within the call's deadline,
	// and a step that stays busy is taken again later.
	Busy []BusyAPI `json:"busy,omitempty"`

	// Find says how to find the resource a create made when its reply was lost, for a type whose identifier the
	// cloud picks (ServerAssignedName).
	Find *FindAPI `json:"find,omitempty"`
}

// PagingAPI says how a list pages by page number, as Scaleway's APIs do: ?page=1&page_size=100.
type PagingAPI struct {
	// PageParam is the page number's query parameter, such as page. Pages start at 1.
	PageParam string `json:"pageParam"`

	// SizeParam is the page size's query parameter, such as page_size, and Size the size the handler asks for.
	SizeParam string `json:"sizeParam,omitempty"`
	Size      int    `json:"size,omitempty"`
}

// BusyAPI is an error that means the resource is busy.
type BusyAPI struct {
	// Status is the HTTP status, such as 409.
	Status int `json:"status"`

	// Reason, when set, must be the error's reason or status, such as operationInProgress, or appear in its message.
	Reason string `json:"reason,omitempty"`
}

// FindAPI finds a create's resource by listing the scope and matching a field.
type FindAPI struct {
	// Field is the property the template sets that the create's resource has too, such as displayName. Empty means the
	// type has none, so every resource in the collection may be the create's.
	Field string `json:"field,omitempty"`

	// CreatedField is the property that holds when the cloud made the resource, in RFC 3339, such as created_at, or a
	// dotted path. A resource made before UCP saved its intent to create isn't the lost create's. Empty means the type
	// doesn't say, so every match may be the create's.
	CreatedField string `json:"createdField,omitempty"`
}

// CallAPI is a call that isn't the API's usual one, such as POST {path}:disable.
type CallAPI struct {
	// Method is the HTTP method. Empty means the usual one.
	Method string `json:"method,omitempty"`

	// Path is the call's path relative to BasePath, with templates as in ResourcePath. Empty means ResourcePath.
	Path string `json:"path,omitempty"`

	// Query are the call's query parameters, with templates as in paths.
	Query map[string]string `json:"query,omitempty"`

	// Body is the call's body, with templates as in paths in its strings.
	Body map[string]any `json:"body,omitempty"`

	// FromList, on a read, means the API has no call that reads one resource, or one that doesn't say when it is gone, so
	// the handler looks for it in the collection's list. Query is then the list's.
	FromList bool `json:"fromList,omitempty"`
}

// GoneAPI is a field whose value means the resource no longer exists, such as state: DELETED.
type GoneAPI struct {
	Field string `json:"field"`
	// Values are the values that mean it. Empty means any value does, such as a deleteTime.
	Values []string `json:"values,omitempty"`
}

// CreateAPI says how a create is sent.
type CreateAPI struct {
	// Method is the HTTP method. Empty means POST on the collection, and PUT on the resource.
	Method string `json:"method,omitempty"`

	// Target is where the create goes. Empty means CreateOnCollection.
	Target CreateTarget `json:"target,omitempty"`

	// Path, when set, is the create's path relative to BasePath, for an API whose create is neither on the collection
	// nor on the resource, such as services/{name}:enable.
	Path string `json:"path,omitempty"`

	// IDParam is the query parameter that carries the resource's name on a create on the collection. Empty means the
	// name goes in the body's name field.
	IDParam string `json:"idParam,omitempty"`

	// BodyField, when set, is the field of the create's body that holds the resource, such as cluster for
	// {"cluster": {...}}.
	BodyField string `json:"bodyField,omitempty"`

	// IDField, when set, is the field next to BodyField that holds the resource's name, such as instanceId.
	IDField string `json:"idField,omitempty"`

	// Beside are properties the create sends next to BodyField rather than in the resource, such as a Bigtable
	// instance's clusters.
	Beside []string `json:"beside,omitempty"`

	// After are properties the create ignores, which are sent once it finishes with their own calls (update.calls), such
	// as the labels of a Compute Engine address.
	After []string `json:"after,omitempty"`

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
	// Alone are top-level fields the cloud takes only in a write of their own, such as Cloud SQL's
	// maintenanceVersion. An update that changes one and other fields sends it first, waits for it, and then sends
	// the rest, one saved step at a time.
	Alone []string `json:"alone,omitempty"`

	// Method is the HTTP method. Empty means PATCH.
	Method string `json:"method,omitempty"`

	// Path, when set, is the update's path relative to BasePath. Empty means ResourcePath.
	Path string `json:"path,omitempty"`

	// Query are the update's query parameters, with templates as in paths, such as autoscaler: "{name}" for an API
	// that updates on the collection.
	Query map[string]string `json:"query,omitempty"`

	// SendBack are fields the update must repeat from the resource as it is now, such as fingerprint, which the API
	// uses to refuse an update made from an old copy.
	SendBack []string `json:"sendBack,omitempty"`

	// Calls are top-level fields the API changes with a call of their own, such as labels with setLabels. An update
	// that changes several fields sends one call at a time, and the other fields last.
	Calls map[string]FieldCallAPI `json:"calls,omitempty"`

	// Dropped are the values to send for fields the template no longer sets, by the field's dotted path, for an API that
	// ignores a null or refuses one, such as retentionDays: 30.
	Dropped map[string]any `json:"dropped,omitempty"`

	// Mask is where the update sends its field mask. Empty means MaskInQuery.
	Mask MaskLocation `json:"mask,omitempty"`

	// DeepMask makes the mask name the changed fields inside an object, such as bigQuery.dense, for an API that ignores or
	// refuses a mask with only the object.
	DeepMask bool `json:"deepMask,omitempty"`

	// MaskField is the field of the body that holds the mask with MaskInBody. Default updateMask.
	MaskField string `json:"maskField,omitempty"`

	// BodyField, when set, wraps the resource in the request body under this field.
	BodyField string `json:"bodyField,omitempty"`
}

// FieldCallAPI is the call that changes one field: a body of {field: value}.
type FieldCallAPI struct {
	// Method is the HTTP method. Empty means POST.
	Method string `json:"method,omitempty"`

	// Path is the call's path relative to BasePath, such as projects/{project}/global/addresses/{name}/setLabels.
	Path string `json:"path"`

	// BodyField is the field of the body that takes the value. Empty means the field's own name.
	BodyField string `json:"bodyField,omitempty"`

	// SendBack are fields the call must repeat from the resource as it is now, such as labelFingerprint.
	SendBack []string `json:"sendBack,omitempty"`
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

// defaultCreateWait covers the clouds whose reads lag their writes. A create the cloud accepted rarely disappears, so
// waiting costs little.
const defaultCreateWait = time.Minute

// CreateWait returns WaitAfterCreate as a duration, or its default.
func (a API) CreateWait() time.Duration {
	if a.WaitAfterCreate == "" {
		return defaultCreateWait
	}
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
	if a.Host == "" && a.ResourcePath == "" {
		// Only Go code serves the type.
		return nil
	}
	if a.Host == "" || a.ResourcePath == "" {
		return fmt.Errorf("the api block of %s needs host and resourcePath", s.TypeName)
	}
	if !strings.Contains(a.ResourcePath, "{name}") && a.Create.Target != CreateNever {
		return fmt.Errorf("the resourcePath of %s must hold {name}", s.TypeName)
	}
	switch a.Create.Target {
	case CreateNever:
	case "", CreateOnCollection:
		if a.CollectionPath == "" && a.Create.Path == "" {
			return fmt.Errorf("the api block of %s needs collectionPath to create on the collection", s.TypeName)
		}
	case CreateOnResource:
	default:
		return fmt.Errorf("the api block of %s has the unknown create target %q", s.TypeName, a.Create.Target)
	}
	for _, field := range a.Create.After {
		if _, ok := a.Update.Calls[field]; !ok {
			return fmt.Errorf("the api block of %s sends %s after the create, so it needs update.calls.%s", s.TypeName, field, field)
		}
	}
	for field, c := range a.Update.Calls {
		if c.Path == "" {
			return fmt.Errorf("the update call of %s in the api block of %s needs a path", field, s.TypeName)
		}
	}
	if a.Gone != nil && a.Gone.Field == "" {
		return fmt.Errorf("the api block of %s needs gone.field", s.TypeName)
	}
	switch a.Update.Mask {
	case "", MaskInQuery, MaskInBody, MaskNone, MaskFields, MaskWhole:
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
	if s.ServerAssignedName && (a.Find == nil || a.ListField == "") {
		return fmt.Errorf("the cloud picks the identifier of %s, so its api block needs find and listField to find a create whose reply was lost", s.TypeName)
	}
	if a.Read != nil && a.Read.FromList && a.ListField == "" {
		return fmt.Errorf("the api block of %s needs listField to read it from a list", s.TypeName)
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
