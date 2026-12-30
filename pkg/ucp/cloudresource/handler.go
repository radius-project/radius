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
	"errors"
	"time"

	"github.com/wI2L/jsondiff"
)

// Operation is an operation on a resource. The values match pkg/ucp/aws/native.Operation.
type Operation string

const (
	OperationCreate Operation = "CREATE"
	OperationUpdate Operation = "UPDATE"
	OperationDelete Operation = "DELETE"
)

// ErrNotFound is returned, or wrapped, by Read, Update, Delete, and Progress when the cloud has no resource with the
// identifier.
var ErrNotFound = errors.New("the cloud resource does not exist")

// NotReady is returned, or wrapped, by a start call (Create, Update, Delete, or Reset) when the cloud can't take the
// call yet because something the resource depends on is busy. The cloud changed nothing, so the caller deploys again
// later: UCP answers 409 with Reason.
type NotReady struct {
	// Reason says what is busy. It is shown to the user, so it names resources and states, never property values.
	Reason string
}

// Error returns the reason.
func (e *NotReady) Error() string {
	return e.Reason
}

// Unreachable is returned, or wrapped, by a handler whose calls go through something that isn't reachable now, such
// as a plugin's pod that is restarting. The cloud wasn't asked, so UCP's worker keeps waiting for the operation
// rather than giving up on it.
type Unreachable struct {
	Err error
}

// Error returns the reason.
func (e *Unreachable) Error() string { return e.Err.Error() }

// Unwrap returns the reason.
func (e *Unreachable) Unwrap() error { return e.Err }

// CredentialError says Radius couldn't sign in to the cloud, or the cloud refused its credential, such as one that
// expired or lacks a permission. A person has to fix the credential; the operation can finish after that.
type CredentialError struct {
	Err error
}

// Error returns the reason.
func (e *CredentialError) Error() string { return e.Err.Error() }

// Unwrap returns the reason.
func (e *CredentialError) Unwrap() error { return e.Err }

// Handler serves one resource type of a cloud through the cloud's API. Properties use the names in the type's
// Schema. Every call takes the Scope of the request, such as a GCP project and location.
//
// A handler starts an operation and returns. UCP queues an operation of its own, and its worker calls Progress until
// the operation finishes. Progress takes one step at a time: it reads the cloud, or makes the call a saved step names
// and returns the next step. A restarted worker calls it again with the last saved step.
type Handler interface {
	// TypeName returns the type the handler serves, such as GCP.Storage/Bucket.
	TypeName() string

	// Options returns how UCP uses the handler.
	Options() Options

	// Read returns the properties of the resource with the identifier, or ErrNotFound. UCP removes the schema's
	// write-only values from what Read and List return.
	Read(ctx context.Context, scope Scope, identifier string) (map[string]any, error)

	// Create starts creating a resource. It returns the identifier when the cloud assigned it, and the cloud's
	// operation token when Progress needs one. A create that fails returns a *Failure, or another error, which UCP
	// reports as a Failure whose Outcome is unknown.
	Create(ctx context.Context, request CreateRequest) (Started, error)

	// Update starts updating the resource.
	Update(ctx context.Context, request UpdateRequest) (Started, error)

	// Delete starts deleting the resource with the identifier. It returns ErrNotFound when the cloud has no such
	// resource.
	Delete(ctx context.Context, scope Scope, identifier string) (Started, error)

	// List returns every resource of the type in the scope. UCP calls it only when Options().List is ListScope.
	List(ctx context.Context, scope Scope) ([]Resource, error)

	// Progress reads how far an operation the handler started has got. It returns ErrNotFound when the cloud has no
	// such resource, which finishes a delete.
	Progress(ctx context.Context, request ProgressRequest) (Progress, error)
}

type radiusOnlyKey struct{}

// WithRadiusOnly returns a context with the Radius-only properties of a resource, for the calls to its handler.
func WithRadiusOnly(ctx context.Context, properties map[string]any) context.Context {
	return context.WithValue(ctx, radiusOnlyKey{}, properties)
}

// RadiusOnly returns the Radius-only properties of the resource a handler is called for (see Schema.RadiusOnlyProperties):
// the template's in a create or an update, and those of the last deploy in a delete.
func RadiusOnly(ctx context.Context) map[string]any {
	properties, _ := ctx.Value(radiusOnlyKey{}).(map[string]any)
	return properties
}

// Validator is implemented by a handler that checks a template before UCP saves anything for it. A value it can't use
// is a *Failure with ClientError set, which the caller gets as 400 with its message.
type Validator interface {
	Validate(properties map[string]any) error
}

// Resetter is implemented by a handler whose type's metadata sets onDelete to reset. On DELETE, UCP calls Reset
// instead of Delete, then waits with Progress for OperationDelete.
type Resetter interface {
	Reset(ctx context.Context, scope Scope, identifier string) (Started, error)
}

// Finder is implemented by a handler whose Options().Recovery is RecoverBySearch.
type Finder interface {
	// Find returns the identifier of the resource a create sent with request made, or "" when the cloud has none.
	// When it can't tell, such as when several resources match or one may predate request.IntentAt, it returns an
	// error, never "", so UCP never makes a second resource.
	Find(ctx context.Context, request CreateRequest) (string, error)
}

// Started is what a start call returns.
type Started struct {
	// Identifier is the identifier the cloud assigned on create, or "" when UCP knew it before the create.
	Identifier string

	// Token is the cloud's handle for the operation, such as the name of a google.longrunning.Operation, or "" when
	// Progress reads the resource itself. UCP saves it on the record and passes it back in ProgressRequest.Token, so
	// a worker that UCP restarts polls the same operation.
	Token string
}

// CreateRequest is a create to start.
type CreateRequest struct {
	Scope Scope

	// Identifier is the identifier the properties give, or "" when the cloud assigns it.
	Identifier string

	// Properties are the template's properties, including write-only values, without read-only ones. When UCP sends
	// a create again for a record whose first create it lost, they are the record's properties without write-only
	// values, and FromRecord is true.
	Properties map[string]any

	// ClientToken is a UUID saved on the record before the first create, and the same on every attempt to create this
	// resource until an operation the cloud started for it fails. A handler sends it as the API's idempotency token, such as a request ID, or tags the create with it.
	ClientToken string

	// FromRecord is true when Properties come from the record of a create UCP lost, rather than a template.
	FromRecord bool

	// IntentAt, in a Find, is when UCP saved the intent to create. A resource the cloud made before it isn't the lost
	// create's. Zero when UCP doesn't know.
	IntentAt time.Time
}

// UpdateRequest is an update to start.
type UpdateRequest struct {
	Scope      Scope
	Identifier string

	// Current is what Read returned, without write-only values, and Desired is the template's properties, including
	// write-only values, without read-only ones.
	Current map[string]any
	Desired map[string]any

	// Patch is the change from Current to Desired that UCP computed, relative to the properties object. It leaves out
	// write-only values whose fingerprint shows they are unchanged, and clears properties the template no longer sets.
	// A handler applies Patch, and reads Desired only for context.
	Patch jsondiff.Patch

	// Token is a UUID saved on the record before the first call of this update, and the same on every attempt to
	// send it, for a handler that sends it as the API's idempotency token.
	Token string
}

// ProgressRequest asks how far an operation has got.
type ProgressRequest struct {
	Scope      Scope
	Identifier string
	Operation  Operation

	// Token is what the start call returned in Started.Token.
	Token string

	// RequestKey is the operation's idempotency key: CreateRequest.ClientToken for a create, and UpdateRequest.Token
	// for an update. A step that calls the cloud again sends a key derived from it, the same on every attempt.
	RequestKey string

	// Since is when UCP started the operation, for a handler whose API shows a create only some time after it returns
	// (see Options.CreateVisibility).
	Since time.Time
}

// Resource is a resource List returns.
type Resource struct {
	Identifier string
	Properties map[string]any
}

// Progress is how far an operation has got.
type Progress struct {
	// Done is true when the operation finished.
	Done bool

	// Failure describes why a finished operation failed, or is nil when it succeeded.
	Failure *Failure

	// Identifier is the identifier the cloud assigned, when a create learns it only when it finishes, such as from a
	// long-running operation's response.
	Identifier string

	// Next, when the operation isn't done, is its next step, such as "send the rest of the update" after a first write
	// finished. UCP saves it on the record as the operation's token before it calls Progress again with it, so a
	// handler that stops between steps loses nothing. Empty means take the same step again.
	Next string

	// State is what the cloud reports now, such as "running", and Waiting is the state UCP waits for, such as "done".
	// Both name the states in the error when UCP stops waiting at the timeout.
	State   string
	Waiting string
}

// Outcome is how much of a failed operation the cloud applied. UCP sets the record's pending values by it:
//
//   - OutcomeRejected: the cloud changed nothing. The pending values are dropped, and the previous last-applied values
//     stay.
//   - OutcomePartial and OutcomeUnknown: the cloud may have applied some of it. The pending values count as possibly
//     applied, so a later deploy that removes one clears it.
//   - OutcomeApplied: the cloud applied all of it, but the operation still failed. The pending values become
//     last-applied.
type Outcome int

const (
	OutcomeUnknown Outcome = iota
	OutcomeRejected
	OutcomePartial
	OutcomeApplied
)

// Failure is why an operation failed. A handler returns it from Progress, or as the error of a start call to say how
// much of the operation the cloud applied.
type Failure struct {
	// Message is shown to the user. It names properties, never their values, because values can hold secrets.
	Message string

	// ClientError is true when the request caused the failure, such as an invalid property value, rather than the
	// cloud. UCP answers a start call's client failure with 400.
	ClientError bool

	// Conflict is true when the cloud can't make the change now, or the resource already exists elsewhere. UCP
	// answers a start call's Conflict failure with 409.
	Conflict bool

	// Throttled is true when the cloud limited the rate of calls. UCP answers a start call's Throttled failure with
	// 429.
	Throttled bool

	// Outcome is how much of the operation the cloud applied. The zero value, OutcomeUnknown, keeps the pending
	// values as possibly applied.
	Outcome Outcome
}

// Error returns the message.
func (f *Failure) Error() string {
	return f.Message
}

// ListSupport is how a type can be listed.
type ListSupport int

const (
	// ListNone means the type can't be listed.
	ListNone ListSupport = iota

	// ListScope means every resource of the type in a scope can be listed.
	ListScope
)

// Recovery is how UCP finds a create it lost after the cloud accepted it, such as when UCP stopped before it saved
// the result. The values match pkg/ucp/aws/native.Recovery.
type Recovery int

const (
	// RecoverByIdentifier means the identifier is known before the create, because the template sets it. UCP saves it
	// on the record before the create and reads the cloud by it: if the cloud has the resource, UCP takes it as the
	// create's, and otherwise it sends the create again.
	RecoverByIdentifier Recovery = iota

	// RecoverByResend means sending the create again with the same CreateRequest.ClientToken returns the first
	// resource, because the API takes an idempotency token.
	RecoverByResend

	// RecoverBySearch means the cloud assigns the identifier and the API takes no idempotency token. The handler tags
	// the create with CreateRequest.ClientToken and implements Finder.
	RecoverBySearch
)

// DefaultTimeout is how long UCP waits for an operation when the handler sets no timeout for it.
const DefaultTimeout = 2 * time.Hour

// Options describe how UCP uses a handler.
type Options struct {
	// List is how the type can be listed.
	List ListSupport

	// Recovery is how UCP finds a create it lost after the cloud accepted it.
	Recovery Recovery

	// CreateTimeout, UpdateTimeout, and DeleteTimeout are how long UCP waits for each operation. Zero means
	// DefaultTimeout.
	CreateTimeout time.Duration
	UpdateTimeout time.Duration
	DeleteTimeout time.Duration

	// CreateVisibility is how long after a create the cloud may still not show the resource to Read, such as Pub/Sub,
	// which is eventually consistent. Within it, UCP's worker takes a read that finds nothing as "not shown yet".
	CreateVisibility time.Duration
}

// Timeout returns how long UCP waits for op.
func (o Options) Timeout(op Operation) time.Duration {
	var timeout time.Duration
	switch op {
	case OperationCreate:
		timeout = o.CreateTimeout
	case OperationUpdate:
		timeout = o.UpdateTimeout
	case OperationDelete:
		timeout = o.DeleteTimeout
	}
	if timeout <= 0 {
		return DefaultTimeout
	}
	return timeout
}
