/*
Copyright 2023 The Radius Authors.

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

// Package native defines native handlers: code that serves an AWS resource type by calling the service's own API
// through the AWS SDK, for types AWS Cloud Control can't create in a region and types with no CloudFormation type.
// A native handler replaces only the calls to Cloud Control. UCP keeps the same record, owner check, comparison, and
// operation status for both, so a record works with either handler.
//
// A handler starts an operation and returns. UCP makes its own operation ID, and the UCP worker calls Progress until
// the operation finishes. Progress only reads AWS, so a restarted worker can call it again. A handler whose start call
// AWS can't take yet, because something the resource depends on is busy, returns NotReady, and the worker sends the
// call once AWS can take it (see Options.ReadyTimeout).
package native

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wI2L/jsondiff"
)

// Operation is an operation on a resource. The values match records.OperationCreate, OperationUpdate, and
// OperationDelete.
type Operation string

const (
	OperationCreate Operation = "CREATE"
	OperationUpdate Operation = "UPDATE"
	OperationDelete Operation = "DELETE"
)

// ErrNotFound is returned, or wrapped, by Read, Update, Delete, and Progress when AWS has no resource with the
// identifier.
var ErrNotFound = errors.New("the AWS resource does not exist")

// OtherProductError is returned, or wrapped, by a handler whose service API also serves other products, when the
// identifier names a resource of another product, such as an Aurora cluster for a DocumentDB handler. The handler
// checks the product before every Read, Update, Delete, Reset, Progress, and Find, and leaves other products out of
// List. UCP fails a PUT, GET, or `existing` with 409, naming the identifier, and changes nothing. A DELETE treats it as
// ErrNotFound: the resource the alias managed is gone, so UCP removes only the record and never touches the other
// product's resource.
type OtherProductError struct {
	// Identifier is the identifier the request used, and Product is the product AWS reports for it, such as
	// aurora-postgresql.
	Identifier string
	Product    string
}

// Error returns a message that names the identifier and the product.
func (e *OtherProductError) Error() string {
	return fmt.Sprintf("the AWS identifier %q belongs to another product (%s)", e.Identifier, e.Product)
}

// NotReady is returned, or wrapped, by a start call (Create, Update, Delete, DeleteWithToken, or Reset) when AWS can't
// take the call yet because something the resource depends on is busy, such as the DB instance of a tenant database
// while RDS backs it up. AWS changed nothing, so the same call, with the same tokens, can be sent again later. A
// handler whose operation makes several calls returns it only before the first change, and a Failure after one, with
// one exception: a step AWS must finish before the next call, such as disabling a Global Accelerator accelerator
// before deleting it, returns NotReady with Changed set. Sending the call again then continues from what AWS has, and
// the next operation of any kind finds, finishes, or undoes the step on its own, so UCP settles such an operation as
// it does any NotReady, and only its messages say that AWS changed part of it.
//
// When the handler sets Options.ReadyTimeout, UCP accepts the request and its worker sends the call again until AWS
// takes it or ReadyTimeout passes. UCP does that only for a call that carries no write-only or secret value, because
// it never stores them, and only for the first attempt of an operation. Otherwise the request gets 409 with Reason.
type NotReady struct {
	// Reason says what is busy, such as `the DB instance "cdb1" is backing-up`. It is shown to the user, so it names
	// resources and states, never property values.
	Reason string

	// WriteOnly is true when the call sends a write-only value that the update's patch doesn't hold, such as a setting
	// that says how AWS applies another change. UCP never stores write-only values, so its worker would send the call
	// without it, and UCP answers 409 instead of waiting (see MarkWriteOnly).
	WriteOnly bool

	// Changed is true when an earlier call of the operation changed AWS, and the call waits for AWS to finish that
	// change, such as a delete that disabled an accelerator and waits for AWS to deploy that. Reason says what AWS
	// changed. UCP's messages then don't say that nothing reached AWS.
	Changed bool
}

// Error returns the reason.
func (e *NotReady) Error() string {
	return e.Reason
}

// MarkWriteOnly returns err, with any NotReady in it marked as a call that sends a write-only value (see
// NotReady.WriteOnly). A handler whose operation reads a write-only value from the template that the patch doesn't
// hold returns its NotReady through it.
func MarkWriteOnly(err error) error {
	var notReady *NotReady
	if errors.As(err, &notReady) {
		notReady.WriteOnly = true
	}
	return err
}

// Handler serves one AWS resource type through the service's own API. Properties use the names in the type's schema,
// in CloudFormation format. region is the AWS region of the request.
type Handler interface {
	// TypeName returns the type the handler serves, such as AWS::DocDB::DBCluster.
	TypeName() string

	// Options returns how UCP uses the handler.
	Options() Options

	// Read returns the properties of the resource with the identifier, or ErrNotFound. Some service APIs return
	// secrets, so UCP removes the schema's write-only values from what Read and List return before it uses or returns
	// them.
	Read(ctx context.Context, region string, identifier string) (map[string]any, error)

	// Create starts creating a resource and returns its identifier. It may return "" when the identifier is known
	// before the create, because UCP already has it. Options().Recovery says how a handler makes a create safe to
	// send again. A create that fails after AWS made the resource, such as a create that makes several calls, returns
	// a *Failure with the identifier when it knows it, so UCP saves it on the record.
	Create(ctx context.Context, request CreateRequest) (string, error)

	// Update starts updating the resource.
	Update(ctx context.Context, request UpdateRequest) error

	// Delete starts deleting the resource with the identifier. It returns ErrNotFound when AWS has no such resource.
	Delete(ctx context.Context, region string, identifier string) error

	// List returns every resource of the type in the region. UCP calls it only when Options().List is ListRegion.
	List(ctx context.Context, region string) ([]Resource, error)

	// Progress reads how far op on the resource has got. It returns ErrNotFound when AWS has no such resource, which
	// finishes a delete.
	Progress(ctx context.Context, region string, identifier string, op Operation) (Progress, error)
}

// IdentifierEncoder is implemented by a handler whose identifier is not its primary identifier values joined with
// "|", such as a type whose identifier values can contain "|". UCP uses it for create, take-over, `existing`,
// recovery, and delete, with either handler, so every path finds the resource by the same identifier.
type IdentifierEncoder interface {
	// Identifier returns the identifier the properties give, or "" when they don't give all of it. A property value
	// it can't use is a *Failure with ClientError set, which the caller gets as 400 with its message. It is the AWS
	// identifier itself and may contain any character, such as the "/" of an S3 ARN; UCP escapes it only where it is
	// the last segment of a resource ID. For a type that has a CloudFormation type, it must be the identifier Cloud
	// Control accepts, because Cloud Control serves the type in some regions.
	Identifier(properties map[string]any) (string, error)
}

// Validator is implemented by a handler that checks a template before UCP saves anything for it. On PUT, UCP reads the
// record, picks the handler that serves the PUT (the one that started a pending operation), and, when that handler
// implements Validator, calls Validate with the template's properties before it recovers, reserves, or takes over
// anything, so a template it rejects is never saved for a later DELETE to send again, such as a lost create UCP sends
// again (see CreateRequest.FromRecord) or a scoped resend's members, and never takes a resource over. UCP doesn't call
// it for an `existing` lookup, an identifier, or a lost create's saved values. A value it can't use is a *Failure with
// ClientError set, which the caller gets as 400 with its message.
type Validator interface {
	Validate(properties map[string]any) error
}

// Resetter is implemented by a handler whose type's metadata sets onDelete to reset, such as an account setting. On
// DELETE, UCP calls Reset instead of Delete, then waits with Progress for OperationDelete, which reports Done when the
// setting is back to AWS's default, or ErrNotFound when the setting then reads as absent. UCP removes the record.
type Resetter interface {
	// Reset starts setting the resource with the identifier back to AWS's default. It returns ErrNotFound when AWS has
	// no such resource.
	Reset(ctx context.Context, region string, identifier string) error
}

// DeletePreparer is implemented by a handler whose delete must send the same value on every attempt, so a retried
// delete never takes a second copy of the data, such as the name of a DocumentDB cluster's final snapshot or the
// idempotency token of an FSx delete. Before the first delete call, UCP calls DeleteToken and saves the value on the
// record, then calls DeleteWithToken instead of Delete with that value on every attempt. A create or update clears the
// value, and so does a delete whose Progress reports that it failed, so the next delete gets a new one. A DeleteWithToken
// call that returns an error, a timeout, or an error while waiting keeps it, because the delete may still be running.
type DeletePreparer interface {
	// DeleteToken returns the value to send with every attempt to delete the resource with the identifier. UCP calls
	// it once per delete, so it may use the current time.
	DeleteToken(ctx context.Context, region string, identifier string) (string, error)

	// DeleteWithToken starts deleting the resource with the identifier, as Delete does, sending token.
	DeleteWithToken(ctx context.Context, region string, identifier string, token string) error
}

// UpdatePreparer is implemented by a handler that keeps state of its own for an update on UCP's record instead of in
// AWS, such as the latest administrative action of an FSx file system that failed before the update, which Progress
// must not take as the update's. Before the first call of an update, UCP calls UpdateState and saves the value on the
// record with UpdateRequest.Token. It passes the value as UpdateRequest.State on every attempt of that update, and
// calls UpdateProgress instead of Progress while it waits for it. UCP stores the value as it is, so it must never
// hold a secret.
type UpdatePreparer interface {
	// UpdateState returns the state to keep for an update of the resource with the identifier to desired, the
	// properties the update applies. UCP calls it once per update, before any update call.
	UpdateState(ctx context.Context, region string, identifier string, desired map[string]any) (string, error)

	// UpdateProgress reads how far the update of the resource has got, as Progress does for OperationUpdate, given
	// the state UpdateState returned for it.
	UpdateProgress(ctx context.Context, region string, identifier string, state string) (Progress, error)
}

// Cleaner is implemented by a handler that puts on a resource what it needs only for a while, such as a tag that
// finds a create UCP lost (see RecoverBySearch), or what older versions kept in AWS, so the resource ends up carrying
// nothing of Radius's. UCP calls Cleanup once a create finished and the record is saved with the identifier and
// without the client token, so a restart before that save can still find the create. A failure is only logged: UCP
// calls Cleanup again at the next deploy of the record, and at each later one until it succeeds. A resource UCP took
// over may carry the marks of a create another alias lost and still has to find, so the handler removes a mark only
// when it holds createToken.
type Cleaner interface {
	// Cleanup removes from the resource with the identifier what the handler no longer needs. createToken is the
	// client token of the create that made the resource, or "" when UCP took it over. It returns nil when there is
	// nothing to remove.
	Cleanup(ctx context.Context, region string, identifier string, createToken string) error
}

// ScopedReader is implemented by a handler whose resource is some members of a parent that others can add members to
// as well, such as users a template adds to an existing IAM group. Read alone sees every member of the parent, so a
// redeploy would remove members added outside Radius. UCP calls ReadScoped instead of Read, with the property sets the
// alias may have applied: the last-applied properties, or the members the alias owns after an update that failed, the
// possibly applied properties, and on a PUT the desired ones. A handler that implements ScopedReader also implements
// ScopedDeleter.
//
// Its Update says which members the alias owns, so a failed or interrupted update never makes a member the parent had
// before, such as one added outside Radius, the alias's. The alias owns the members it owned before (UpdateRequest.Owned),
// without those whose removal AWS confirmed, and with those the update may have added: members the read before the
// update didn't show, whose own add succeeded, may have applied, or was being sent. Update calls
// UpdateRequest.Checkpoint before each call that adds members, with them, and after each removal AWS confirmed, without
// it, and a failed Update reports what the alias owns in Failure.Owned (see awsapi.ChangeMembers). Its Create does the
// same from CreateRequest.Owned, adding only the members CreateRequest.Current doesn't list, so a failed or lost create
// never owns a member the parent had before either. Once a deploy succeeds, the alias owns the members its template
// lists.
type ScopedReader interface {
	// ReadScoped returns the properties of the resource with the identifier, with only the members that one of
	// managed lists, or ErrNotFound when the parent has none of them. managed is nil when UCP has no record of the
	// resource, such as for `existing`, and then every member is returned.
	ReadScoped(ctx context.Context, region string, identifier string, managed []map[string]any) (map[string]any, error)
}

// ScopedDeleter is implemented by a handler that implements ScopedReader. UCP calls DeleteScoped instead of Delete,
// with the property sets the alias may have applied, as for ReadScoped outside a PUT, so the delete removes only the
// members the alias may have added and leaves the rest of the parent as it is.
type ScopedDeleter interface {
	// DeleteScoped starts removing the members managed lists from the resource with the identifier. It returns
	// ErrNotFound when the parent has none of them.
	DeleteScoped(ctx context.Context, region string, identifier string, managed []map[string]any) error
}

// RecordReader is implemented by a handler that can't read some properties while the resource is in some states, such
// as the tags of a DAX cluster, which DAX returns only while the cluster is available. UCP calls ReadRecorded instead
// of Read, with the properties its record shows the resource has: the last-applied properties, when no operation left
// values unconfirmed. recorded is nil when UCP has no record of the resource, such as for `existing` and a take-over,
// or its values aren't confirmed. The handler takes the properties it can't read from recorded. When recorded is nil,
// it leaves them out and returns their names as unknown, so UCP doesn't take them as absent: a deploy that no longer
// sets one that the record may own gets 409 and changes nothing, because UCP can't tell what to remove, and a later
// deploy removes it once AWS returns it.
type RecordReader interface {
	// ReadRecorded returns the properties of the resource with the identifier, as Read does, and the names of the
	// top-level properties it couldn't read and left out, such as Tags.
	ReadRecorded(ctx context.Context, region string, identifier string, recorded map[string]any) (properties map[string]any, unknown []string, err error)
}

// IdentifierResolver is implemented by a handler whose identifier has more than one form for one resource, such as one
// that names a default value, like the current account, or leaves it out. UCP resolves every identifier it takes from
// a template or a name to the handler's one form, before it looks up the alias that holds it, reserves it, or saves
// it. The identifiers the handler returns, from Create, Find, and List, must already be in that form. A record holds
// the resolved form, so a request by alias needs no resolving.
type IdentifierResolver interface {
	// ResolveIdentifier returns the handler's one form of identifier. An error is reported as handleError reports a
	// handler's error, such as 400 for a client failure.
	ResolveIdentifier(ctx context.Context, region string, identifier string) (string, error)
}

// CreateChecker is implemented by a handler whose Options().Recovery is RecoverByIdentifier and whose identifier names
// something another writer can make or replace with the same identifier, such as the resource policy of a resource.
// Finding a resource by the identifier then doesn't show that a create made it. Before UCP takes a resource it finds
// by the identifier of a create that may have reached AWS, one UCP lost or whose outcome is unknown, as that create's,
// it calls MadeByCreate with the create's properties, without write-only values. When it returns false, a PUT gets 409
// and changes nothing, and a DELETE removes only the record and leaves the resource in AWS.
type CreateChecker interface {
	// MadeByCreate reports whether the resource AWS has with the identifier is what a create of properties made, such
	// as a policy that means the same as the create's. It returns ErrNotFound when AWS has no such resource.
	MadeByCreate(ctx context.Context, region string, identifier string, properties map[string]any) (bool, error)
}

// Finder is implemented by a handler whose Options().Recovery is RecoverBySearch.
type Finder interface {
	// Find returns the identifier of the resource a create sent with request made, or "" when AWS has none. It finds
	// the resource by the tag Create added with request.ClientToken, or by values AWS keeps unique. When it can't tell,
	// it returns an error, never "". Find must not create a resource unless Options().FindMayCreate is true.
	Find(ctx context.Context, request CreateRequest) (string, error)
}

// CreateRequest is a create to start.
type CreateRequest struct {
	Region string

	// Properties are the template's properties, including write-only values, and the name UCP generated when the
	// template leaves out Options().NameProperty. When UCP sends a create again to find a resource before a delete,
	// the template is not available, so Properties are those of the last create without write-only values. A create
	// UCP's worker sends after it waited (see NotReady) has the template's properties, which set no write-only value.
	Properties map[string]any

	// ClientToken is a UUID saved on the record before the first create, and the same on every attempt to create
	// this resource. It identifies the operation: UCP generates names from it, and a handler sends it as the API's
	// idempotency token or tags the create with it. UCP may call Create more than once with the same ClientToken,
	// including from concurrent requests, and each call must return the same resource without creating a second one.
	ClientToken string

	// FromRecord is true when Properties come from the record of a create UCP lost, rather than a template: UCP
	// searches with them (Find), or a DELETE sends the create again. The create was accepted when it was first sent,
	// so a handler reads them as it did then, and doesn't reject a value it has rejected since, such as an enum set to
	// "" (see awsapi.DecodeUnchecked).
	FromRecord bool

	// Held, set only for Find, reports whether another alias holds the resource with the identifier. A handler whose
	// search can match resources other aliases manage, because AWS accepts duplicates, leaves those out before it
	// counts the matches, so they don't make the search ambiguous.
	Held func(ctx context.Context, identifier string) (bool, error)

	// Current, for a handler that implements ScopedReader, is what ReadScoped returned for the members Properties list,
	// read before the create, or nil when the parent had none of them. A create adds only the members it doesn't list,
	// so a member the parent had before, such as one added outside Radius, never becomes the alias's this way. It is
	// nil outside UCP's request, such as in a test, and then every member counts as new.
	Current map[string]any

	// Owned and Checkpoint are as in UpdateRequest, for a create of a handler that implements ScopedReader. Owned is
	// empty for a new create, and the members the lost create may have added when UCP sends it again.
	Owned      []map[string]any
	Checkpoint func(owned []map[string]any) error
}

// Recovery is how UCP finds a create it lost after AWS accepted it, such as when UCP stopped before it saved the
// result. The next PUT, or a DELETE, finds the resource instead of creating a second one.
type Recovery int

const (
	// RecoverByIdentifier means the identifier is known before the create, because the template sets it or UCP
	// generates it (see Options.NameProperty). UCP saves it on the record before the create and reads AWS by it: if
	// AWS has the resource, UCP waits for it, and otherwise it sends the create again. A create whose identifier the
	// template doesn't give fails with 400 before UCP calls AWS.
	RecoverByIdentifier Recovery = iota

	// RecoverByResend means sending the create again returns the first resource: AWS assigns the identifier and the
	// API takes an idempotency token, which the handler sets to CreateRequest.ClientToken, or the call is safe to
	// repeat, such as adding a user to a group. UCP sends the create again, possibly from two requests at once, before
	// it reserves the record, so Create with the same ClientToken must return the same resource every time.
	RecoverByResend

	// RecoverBySearch means AWS assigns the identifier and the API takes no idempotency token. The handler tags the
	// create with CreateRequest.ClientToken, or relies on values AWS keeps unique, and implements Finder. UCP calls
	// Find, and sends the create again only when AWS has no such resource.
	RecoverBySearch
)

// UpdateRequest is an update to start.
type UpdateRequest struct {
	Region     string
	Identifier string

	// Current is what Read returned, without write-only values, and Desired is the template's properties, including
	// write-only values. On an update UCP's worker sends after it waited (see NotReady), Desired has no write-only
	// values and Current no secret ones, because UCP never stores them, and Patch changes none.
	Current map[string]any
	Desired map[string]any

	// Patch is the change from Current to Desired that UCP computed, relative to the properties object. It leaves
	// out write-only values whose fingerprint shows they are unchanged, and clears properties the template no longer
	// sets. A handler applies Patch, and reads Desired only for context.
	Patch jsondiff.Patch

	// Token is a UUID saved on the record before the first call of this update, and the same on every attempt to
	// send it: a request that resumes an update UCP reserved but never tracked, or the next deploy after an update
	// call whose outcome UCP can't tell or that UCP stopped waiting for, sends it again. A handler sends it as the
	// API's idempotency token, so a resent update isn't applied twice. A new update, including one after this update
	// finished in AWS or AWS rejected its first attempt, gets a new token. It is never returned to the caller.
	Token string

	// State is what UpdatePreparer.UpdateState returned before the first call of this update, for a handler that
	// implements it, and "" otherwise.
	State string

	// Owned, for a handler that implements ScopedReader, are the members the alias owned before this update, without
	// those another alias holds, as property sets in the form ReadScoped takes. Update reports what the alias owns from
	// them (Checkpoint and Failure.Owned).
	Owned []map[string]any

	// Checkpoint, for a handler that implements ScopedReader, saves owned on UCP's record as the members the alias owns,
	// so an update UCP stops in owns them. Update calls it before each call that adds members, with them, so the record
	// only ever owns members of calls that started, and after each call AWS confirmed that removes members, without them.
	// When it fails, Update makes no more calls. It is nil outside UCP's update, such as in a test.
	Checkpoint func(owned []map[string]any) error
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

	// State is what AWS reports now, such as "creating", and Waiting is the state UCP waits for, such as "available".
	// Both name the states in the error when UCP stops waiting at the timeout.
	State   string
	Waiting string
}

// Outcome is how much of a failed operation AWS applied. UCP sets the record's pending values by it:
//
//   - OutcomeRejected: AWS changed nothing. The pending values are dropped, so the previous last-applied values stay.
//   - OutcomePartial: AWS applied some of the operation, such as an operation that makes several calls failing after
//     the first. The pending values are kept as possibly applied, so a later deploy that removes one clears it. The
//     next deploy reads AWS and makes only the calls still needed.
//   - OutcomeUnknown: UCP stopped before it saw the result, or AWS's answer doesn't say. The same as OutcomePartial.
//   - OutcomeApplied: AWS applied all of it, but the operation still failed, such as a call after the last change.
//     The pending values become last-applied.
type Outcome int

const (
	OutcomeUnknown Outcome = iota
	OutcomeRejected
	OutcomePartial
	OutcomeApplied
)

// Failure is why an operation failed. A handler returns it from Progress, or as the error of a start call (Create,
// Update, Delete, or Reset) to say how much of the operation AWS applied. A start call that returns another error is
// OutcomeRejected when AWS rejected the call as a client fault, and OutcomeUnknown otherwise.
type Failure struct {
	// Message is shown to the user. It names properties, never their values, because values can hold secrets.
	Message string

	// ClientError is true when the request caused the failure, such as an invalid property value, rather than AWS.
	ClientError bool

	// Conflict is true when AWS can't make the change now because the resource, or the one it belongs to, is busy
	// with another change that ends on its own, such as an RDS instance changing another tenant database. UCP
	// answers a start call's Conflict failure with 409, so the caller deploys again later.
	Conflict bool

	// Throttled is true when AWS limited the rate of calls, which isn't the request's fault. UCP answers a start
	// call's Throttled failure with 429 and the code Throttled, so the caller deploys again later. Outcome still says
	// how much of the operation AWS applied.
	Throttled bool

	// Outcome is how much of the operation AWS applied. The zero value, OutcomeUnknown, keeps the pending values as
	// possibly applied.
	Outcome Outcome

	// Owned, for a failed Create or Update of a handler that implements ScopedReader, are the members the alias owns
	// after the failure, as property sets in the form ReadScoped takes (see ScopedReader). nil means the handler doesn't
	// say: UCP keeps what the last Checkpoint saved, or what the alias owned before when Outcome is OutcomeRejected.
	Owned []map[string]any

	// NotMadeByCreate, for a Find, is true when AWS has a resource the search matches that the lost create didn't make,
	// such as another writer's with the same name, which a create sent again with the record's client token showed. A
	// PUT gets the failure, and a DELETE removes only the record and leaves the resource in AWS.
	NotMadeByCreate bool
}

// Error returns the message.
func (f *Failure) Error() string {
	return f.Message
}

// IsClientError reports whether the request caused the failure.
func (f *Failure) IsClientError() bool {
	return f.ClientError
}

// IsThrottled reports whether AWS limited the rate of calls.
func (f *Failure) IsThrottled() bool {
	return f.Throttled
}

// ListSupport is how a type can be listed.
type ListSupport int

const (
	// ListNone means the type can't be listed.
	ListNone ListSupport = iota

	// ListRegion means every resource of the type in a region can be listed.
	ListRegion

	// ListParent means the type can be listed only under a parent resource, such as the objects in an S3 bucket.
	ListParent
)

// Routing is what UCP does with a type a native handler serves in a region where Cloud Control can create it.
type Routing int

const (
	// RoutingUndeclared is the zero value. NewRegistry rejects it for a type that has a CloudFormation type.
	RoutingUndeclared Routing = iota

	// SwitchToCloudControl makes Cloud Control serve the type in every region where it can create it. Declare it only
	// when Cloud Control's handler does everything the native handler does, including on delete.
	SwitchToCloudControl

	// KeepNative makes the native handler serve the type in every region, such as one whose delete takes a final
	// snapshot that Cloud Control's delete doesn't take.
	KeepNative
)

// DefaultTimeout is how long UCP waits for an operation when the handler sets no timeout for it.
const DefaultTimeout = 2 * time.Hour

// Options describe how UCP uses a handler.
type Options struct {
	// Routing is what UCP does in a region where Cloud Control can create the type. A type that has a CloudFormation
	// type must declare it, so a handler never loses what only it does, such as a final snapshot on delete, when AWS
	// adds Cloud Control support for the type. A hand-written type always uses its handler, so UCP ignores it.
	Routing Routing

	// List is how the type can be listed.
	List ListSupport

	// Recovery is how UCP finds a create it lost after AWS accepted it.
	Recovery Recovery

	// FindMayCreate is true when Finder.Find may send a create if AWS never received the original call.
	// Such recovery requires write approval, even when Recovery is RecoverBySearch.
	FindMayCreate bool

	// NameProperty is the top-level property that names the resource when AWS lets the caller choose the name, or ""
	// when there is none. When the template leaves it out, UCP generates a name from CreateRequest.ClientToken that
	// fits the property's rules in the schema (see NameRules), and sends it with the create. The property stays
	// optional, because the same template must also work where Cloud Control serves the type, and Cloud Control
	// generates its own name.
	NameProperty string

	// Equivalent, when set, reports whether a value AWS returns means the same as the template's, for values AWS
	// returns in another form that the schema's propertyTransform can't express, such as an engine version 5.0 that
	// comes back as 5.0.0. Such values don't count as changes. path is the property's path relative to the properties
	// object, with "/" between segments, such as EngineVersion or Config/Version. A map key that holds "/" or "~" is
	// escaped as in a JSON Pointer (see awsoperations.PathSegments). UCP uses the schema's
	// propertyTransform first, so prefer it where it can express the rule. UCP doesn't call Equivalent for a value that
	// leaves out something the last deploy set, such as a field inside a list item, so a rule that lets AWS's value
	// hold more than the template, such as defaults AWS fills in, never hides a removal.
	Equivalent func(path string, template any, aws any) bool

	// TemplateEquivalent is Equivalent for a rule that also depends on another value the template sets, such as an
	// engine version AWS upgrades on its own only while the template lets it. properties are the template's
	// properties. UCP uses it where it uses Equivalent, with the same limits.
	TemplateEquivalent func(properties map[string]any, path string, template any, aws any) bool

	// RecordedEquivalent is Equivalent for a rule only a record of the last deploy can justify, such as a KMS alias AWS
	// reports as the key's ARN, or values AWS adds to a create-only list that could also have been set outside the
	// template. UCP uses it only where the last deploy set the template's value, so it never counts AWS's value as the
	// template's without a record, such as when a PUT takes over a resource by name. Such a value the template changes
	// is then always a change.
	RecordedEquivalent func(path string, template any, aws any) bool

	// Members, for a handler that implements ScopedReader and gives each alias its own identifier, names the members
	// two aliases must not both hold (see Members).
	Members *Members

	// OwnedKeys, for a handler that implements ScopedReader, are top-level properties that only the members the alias
	// owns hold (Failure.Owned and UpdateRequest.Checkpoint), such as Lake Formation grant options owned without their
	// permission. UCP leaves them out of every other property set it gives the handler, such as the last-applied
	// properties of a record an older UCP saved from a template that set one.
	OwnedKeys []string

	// DisruptiveUpdate is true for a type whose update restarts or interrupts the resource, such as one that must be
	// stopped to change, so an update UCP doesn't need costs more than a failed deploy. When Equivalent counts AWS's
	// value as the template's, but UCP can't tell whether AWS added the extra values or an earlier deploy set them,
	// UCP fails the deploy with 409 and changes nothing, instead of sending the template's value. The default sends
	// it, because an update AWS can undo is better than a value Radius set and no longer owns left in AWS.
	DisruptiveUpdate bool

	// CreateTimeout, UpdateTimeout, and DeleteTimeout are how long UCP waits for each operation. Zero means
	// DefaultTimeout.
	CreateTimeout time.Duration
	UpdateTimeout time.Duration
	DeleteTimeout time.Duration

	// ReadyTimeout is how long UCP's worker waits for AWS to take a start call that returned NotReady, before it fails
	// the operation. Zero means UCP doesn't wait, and the request gets 409. A handler whose resource is some members of
	// a parent (ScopedReader) can't set it, because its delete needs the members other aliases hold, which UCP reads
	// at the request.
	ReadyTimeout time.Duration

	// CreateVisibility is how long after a create AWS may still not show the resource to Find, Progress, or Read, such
	// as a list that lags a few seconds behind a create. Zero means AWS shows a create as soon as it accepts it. It is
	// at most MaxCreateVisibility.
	//
	// Within it, UCP takes a lookup of the record's lost or running create that finds nothing as "not shown yet", not
	// as "never made": the worker keeps polling, and a PUT or DELETE that recovers the create looks again for the rest
	// of it, within a short budget, and otherwise gets 409 and keeps the record. It never sends the create again or
	// removes the record then. A handler doesn't wait for a create to show itself; it declares the lag here.
	CreateVisibility time.Duration
}

// MaxCreateVisibility is the longest Options.CreateVisibility a handler can set, so a PUT or DELETE that recovers a
// lost create gets 409 for at most this long.
const MaxCreateVisibility = 2 * time.Minute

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
