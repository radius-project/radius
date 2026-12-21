// Package cloudresource defines the provider contract for cloud resources managed by UCP.
package cloudresource

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"
)

// Scope identifies a provider plane and its provider-specific routing values.
type Scope struct {
	Plane  string            `json:"plane"`
	Values map[string]string `json:"values"`
}

// Operation identifies a resource mutation.
type Operation string

const (
	Create Operation = "CREATE"
	Update Operation = "UPDATE"
	Delete Operation = "DELETE"
)

// ErrNotFound means the provider did not find the resource.
var ErrNotFound = errors.New("cloud resource not found")

// ErrConflict means the provider rejected a mutation due to a conflict.
var ErrConflict = errors.New("cloud resource conflict")

// NotReady means a start request was rejected before it made any changes.
type NotReady struct{ Reason string }

func (e *NotReady) Error() string { return e.Reason }

// Failure means the provider reported a definitive operation failure.
type Failure struct {
	Reason      string
	Identity    string
	ClientError bool
}

func (e *Failure) Error() string { return e.Reason }

// Handler serves one resource type. Provider operations use identities, not Radius aliases.
type Handler interface {
	TypeName() string
	Options() Options
	Read(context.Context, Scope, string) (map[string]any, error)
	Create(context.Context, Scope, CreateRequest) (Progress, error)
	Update(context.Context, Scope, UpdateRequest) (Progress, error)
	Delete(context.Context, Scope, string) (Progress, error)
	List(context.Context, Scope) ([]Resource, error)
	Progress(context.Context, Scope, PendingOperation) (Progress, error)
}

// Options describes the provider's supported operations and polling cadence.
type Options struct {
	CanList      bool
	PollInterval time.Duration
}

// CreateRequest carries the desired properties and known identity, if any.
type CreateRequest struct {
	Identity   string
	Properties map[string]any
	Token      string
}

// UpdateRequest carries desired changes. A nil value means clear the property.
type UpdateRequest struct {
	Identity   string
	Properties map[string]any
	Token      string
}

// Resource holds provider identity and observed properties.
type Resource struct {
	Identity   string
	Properties map[string]any
}

// Progress describes a synchronous result or the token for an asynchronous operation.
type Progress struct {
	Done       bool
	Identity   string
	Token      string
	Properties map[string]any
}

// PendingOperation holds the non-secret state needed to poll a started mutation.
type PendingOperation struct {
	Kind     Operation `json:"kind"`
	Identity string    `json:"identity,omitempty"`
	Token    string    `json:"token,omitempty"`
}

// Record tracks a Radius alias independently of provider identity.
type Record struct {
	Alias        string            `json:"alias"`
	Identity     string            `json:"identity,omitempty"`
	Owner        string            `json:"owner,omitempty"`
	LastApplied  map[string]any    `json:"lastApplied"`
	Fingerprints map[string]string `json:"fingerprints,omitempty"`
	Pending      *PendingOperation `json:"pendingOperation,omitempty"`
}

// Schema describes the resource's properties and provider-specific REST bindings.
// Lifecycle lists use JSON Pointers rooted at /properties.
type Schema struct {
	TypeName             string                     `json:"typeName"`
	APIVersion           string                     `json:"apiVersion"`
	Properties           map[string]json.RawMessage `json:"properties"`
	Required             []string                   `json:"required,omitempty"`
	CreateOnlyProperties []string                   `json:"createOnlyProperties,omitempty"`
	ReadOnlyProperties   []string                   `json:"readOnlyProperties,omitempty"`
	WriteOnlyProperties  []string                   `json:"writeOnlyProperties,omitempty"`
	PrimaryIdentifier    []string                   `json:"primaryIdentifier"`
	ServerAssignedName   bool                       `json:"serverAssignedName,omitempty"`
	API                  *RESTAPI                   `json:"api,omitempty"`
}

// RESTAPI specifies paths relative to BaseURL. Path variables use braces.
type RESTAPI struct {
	BaseURL          string `json:"baseUrl"`
	CreateMethod     string `json:"createMethod"`
	CreatePath       string `json:"createPath"`
	GetPath          string `json:"getPath"`
	PatchPath        string `json:"patchPath,omitempty"`
	DeletePath       string `json:"deletePath"`
	ListPath         string `json:"listPath,omitempty"`
	ListField        string `json:"listField,omitempty"`
	IDQueryParameter string `json:"idQueryParameter,omitempty"`
	ProjectQuery     string `json:"projectQueryParameter,omitempty"`
	UpdateMaskQuery  string `json:"updateMaskQueryParameter,omitempty"`
	LROStyle         string `json:"lroStyle,omitempty"`
}

// Diff returns mutations to reconcile desired top-level properties. Properties
// not previously managed by Radius are left alone when absent from desired.
func Diff(lastApplied, observed, desired map[string]any) map[string]any {
	changes := map[string]any{}
	for key, value := range desired {
		if current, ok := observed[key]; !ok || !reflect.DeepEqual(current, value) {
			changes[key] = value
		}
	}
	for key := range lastApplied {
		if _, managed := desired[key]; !managed && observed[key] != nil {
			changes[key] = nil
		}
	}
	return changes
}

// Fingerprint computes a keyed hash of one secret value for equality checks.
func Fingerprint(key []byte, path string, value any) (string, error) {
	if len(key) < sha256.Size {
		return "", errors.New("fingerprint key must contain at least 32 bytes")
	}
	data, err := json.Marshal([]any{path, value})
	if err != nil {
		return "", fmt.Errorf("encoding secret fingerprint at %q: %w", path, err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// SortedFields returns property names in deterministic order for a field mask.
func SortedFields(properties map[string]any) []string {
	return slices.Sorted(maps.Keys(properties))
}

// Wait polls a started operation until it finishes, the provider returns an error,
// or the context expires. The caller owns persistence and retries.
func Wait(ctx context.Context, h Handler, scope Scope, op PendingOperation) (Progress, error) {
	interval := h.Options().PollInterval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return Progress{}, ctx.Err()
		case <-ticker.C:
		}
		result, err := h.Progress(ctx, scope, op)
		if op.Kind == Delete && errors.Is(err, ErrNotFound) {
			return Progress{Done: true, Identity: op.Identity}, nil
		}
		if err != nil || result.Done {
			return result, err
		}
	}
}
