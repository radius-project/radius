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

package datamodel

import (
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
)

// AWSResource is UCP's record of one AWS resource it deploys. It is stored under the resource ID that ends in the
// alias the template sets, for example /planes/aws/aws/accounts/{account}/regions/{region}/providers/AWS.EC2/VPC/app-vpc.
//
// The record is internal to UCP. A GET on the resource still reads the resource from AWS.
type AWSResource struct {
	// ID, name (the alias), type, and provisioningState. Provisioning, Updating, and Deleting mean an operation is in
	// progress. Accepted means UCP saved the record before calling AWS, and nothing is polling the operation yet.
	v1.BaseResource

	// Properties are the properties of the record.
	Properties AWSResourceProperties `json:"properties"`
}

// AWSResourceProperties are the properties of an AWS resource record.
type AWSResourceProperties struct {
	// AWSIdentifier is what Cloud Control finds the resource by, such as vpc-0a1b2c3d. A native handler stores the
	// same value, so a record works with either handler. It is saved before the create when the properties give it,
	// such as BucketName, and when the create finishes otherwise.
	AWSIdentifier string `json:"awsIdentifier,omitempty"`

	// Owner is who deploys this alias. A PUT or DELETE from a different owner fails.
	Owner string `json:"owner"`

	// LastApplied is the properties from the last successful deploy, without write-only values. A property in it
	// that the template no longer sets is cleared in AWS. It is nil until a deploy succeeds, including after UCP takes
	// over a resource, and it is saved without omitempty so an empty map stays distinct from nil.
	LastApplied map[string]any `json:"lastApplied"`

	// PendingLastApplied holds the new last-applied properties, without write-only values, while an operation is in
	// progress. UCP saves it before it calls AWS. It becomes LastApplied when AWS succeeds, and is dropped when AWS
	// fails, so the previous LastApplied stays.
	PendingLastApplied map[string]any `json:"pendingLastApplied"`

	// OwnedMembers, for a native handler whose resource is some members of a parent (native.ScopedReader), are the
	// members the alias owns, as property sets the handler reads them by, while an update is in progress or after one
	// failed: UCP saves the members the alias owns when the update starts, the handler saves them again before each
	// call that adds members and after each confirmed removal (native.UpdateRequest.Checkpoint), and UCP saves those it
	// owns once the update fails. While it isn't nil, UCP reads, updates, and deletes the members it lists instead of
	// those LastApplied lists. It is cleared once a deploy succeeds, and saved without omitempty so an empty list stays
	// distinct from nil.
	OwnedMembers []map[string]any `json:"ownedMembers"`

	// UnresolvedPaths are paths of LastApplied, like the keys of FlattenProperties in pkg/aws/operations, whose value
	// isn't confirmed in AWS: an operation that changed them failed partway, or UCP can't tell how it ended, and its
	// values were kept as possibly applied. AWS may still hold values LastApplied no longer has at these paths, such
	// as a field inside a list item. A deploy sends the template's value at them, and they are cleared once a deploy
	// succeeds. A key that holds "/" or "~" is escaped in a path as in a JSON Pointer, as "~1" and "~0".
	UnresolvedPaths []string `json:"unresolvedPropertyPaths,omitempty"`

	// LegacyUnresolvedPaths are unresolved paths that UCP saved before it escaped keys in paths, with each key as it is.
	// A key that holds "/" makes such a path ambiguous, so it isn't converted: UCP matches it against each path written
	// the same way, as it did when it saved it. UCP adds no new paths here, and clears them with UnresolvedPaths.
	LegacyUnresolvedPaths []string `json:"unresolvedPaths,omitempty"`

	// Fingerprints are the fingerprints of the write-only values of the last successful deploy. UCP compares them
	// with the template's values, because AWS never returns write-only values, so an unchanged value is not sent.
	Fingerprints *AWSFingerprints `json:"fingerprints,omitempty"`

	// PendingFingerprints holds the new fingerprints while an operation is in progress, like PendingLastApplied.
	PendingFingerprints *AWSFingerprints `json:"pendingFingerprints,omitempty"`

	// PendingOperation is the operation in progress: CREATE, UPDATE, or DELETE. The async worker sets
	// provisioningState to Updating for every operation, so the state alone cannot tell them apart.
	PendingOperation string `json:"pendingOperation,omitempty"`

	// ClientToken is a UUID that UCP generates before the first create and sends with every attempt to create the
	// resource, so Cloud Control treats a retry as the same request. It is cleared when the create succeeds, so a
	// record that has one has a first create that has not finished. A failed create removes the record, unless AWS
	// reported the resource's identifier. When UCP's worker sends a create again (see Resend), it saves the new call's
	// token here first.
	ClientToken string `json:"clientToken,omitempty"`

	// RequestToken is the token Cloud Control returns when it accepts a create, update, or delete. UCP polls the
	// request with it, and uses it as the operation ID. For an operation a native handler serves, it is the operation
	// ID UCP makes, and the worker polls the handler instead.
	RequestToken string `json:"requestToken,omitempty"`

	// Handler is what serves the operation in progress, or served the last one: "native" for a native handler, and
	// empty for Cloud Control. An operation finishes with the handler that started it, even when the region has since
	// gained or lost Cloud Control support for the type.
	Handler string `json:"handler,omitempty"`

	// DeleteToken is the value a native handler sends with every attempt to delete the resource, such as the name of a
	// final snapshot (see native.DeletePreparer). UCP saves it before the first delete call, so a retried delete never
	// takes a second copy. It is cleared when a create or update starts, and when the delete's progress reports that
	// it failed. A delete call that returns an error, a timeout, or an error while waiting keeps it.
	DeleteToken string `json:"deleteToken,omitempty"`

	// UpdateToken is a UUID UCP makes before the first call of a native update. UCP sends it with every attempt of
	// that update (native.UpdateRequest.Token). A request that resumes an update UCP reserved but never tracked, or a
	// deploy after an update call whose outcome UCP can't tell or that UCP stopped waiting for, sends it again. It is
	// cleared when the update finishes in AWS, when AWS rejects its first attempt, and when another operation starts.
	// Each attempt has its own operation ID, so a resend of an update that timed out isn't taken as the one that
	// finished.
	UpdateToken string `json:"updateToken,omitempty"`

	// UpdateIntent is a hash of the values the update UpdateToken names applies, its last-applied properties and
	// fingerprints. A deploy sends the update token again only when it applies the same values, so a token never
	// covers two different updates.
	UpdateIntent string `json:"updateIntent,omitempty"`

	// UpdateState is the state a native handler keeps for the update UpdateToken names (see native.UpdatePreparer).
	// UCP saves and clears it with UpdateToken. It never holds a secret.
	UpdateState string `json:"updateState,omitempty"`

	// CreateToken is the client token of the create that made the resource, kept after the create finished until the
	// native handler cleaned the resource up (native.Cleaner), so the handler removes only this create's marks. It is
	// empty for a resource UCP took over.
	CreateToken string `json:"createToken,omitempty"`

	// CleanedUpAt is when the native handler removed what it put on the resource only for a while (native.Cleaner),
	// or nil until then. While it is nil, each deploy of the record asks the handler again.
	CleanedUpAt *time.Time `json:"cleanedUpAt,omitempty"`

	// CreateSentAt is when UCP last sent, or last heard back from, a call of the record's first create of a native
	// handler, or nil when it sent none, such as for a resource it took over, or an older UCP saved the record. Within
	// the handler's native.Options.CreateVisibility of it, a lookup, read, or delete that doesn't find the resource means
	// AWS may not show it yet. It stays after the create finishes, because AWS's reads may still lag then, and the next
	// create replaces it.
	CreateSentAt *time.Time `json:"createSentAt,omitempty"`

	// StartState is set while a native handler's first call of the operation in progress waits for AWS to take it,
	// because the handler reported that something the resource depends on is busy (see native.NotReady): "waiting"
	// when nothing reached AWS, and "sending" while the worker's call may be in flight. It is empty once AWS took the
	// call, and for an operation that never waited. StartReason is the last reason the handler gave, and StartChanged
	// whether an earlier call of the operation changed AWS (native.NotReady.Changed). An older UCP leaves
	// StartChanged out, so its messages say nothing reached AWS.
	StartState   string `json:"startState,omitempty"`
	StartReason  string `json:"startReason,omitempty"`
	StartChanged bool   `json:"startChanged,omitempty"`

	// StartHolder names the worker that claimed the call (StartState "sending"), and StartRenewal counts how often it
	// renewed the claim while it sends. Another worker that finds the call claimed waits until it sees the claim stop
	// changing for records.StaleAfter, because its sender may still run.
	StartHolder  string `json:"startHolder,omitempty"`
	StartRenewal int    `json:"startRenewal,omitempty"`

	// StartPatch and StartCurrent are the patch and the properties AWS had, without write-only or secret values, of
	// a waiting native update, which the worker sends. They are cleared once AWS took the call.
	StartPatch   []map[string]any `json:"startPatch,omitempty"`
	StartCurrent map[string]any   `json:"startCurrent,omitempty"`

	// Resend is set while a Cloud Control operation runs whose call UCP's worker can send again from the record when
	// AWS fails it for a temporary reason, such as NetworkFailure (see awsresources). It is nil for a native operation,
	// for a create or an update that carries a write-only or secret value, which UCP never stores, and for a create
	// whose identifier AWS assigns, since UCP can't tell whether a failed one made a resource.
	Resend *AWSResend `json:"resend,omitempty"`

	// UnconfirmedCreate is set when the first create of a resource whose identifier AWS assigns failed for a reason
	// on AWS's side without reporting an identifier, so AWS may have made a resource UCP can't find. A PUT then fails
	// with 409 until a DELETE removes the record, so UCP never makes a second resource on its own.
	UnconfirmedCreate *AWSUnconfirmedCreate `json:"unconfirmedCreate,omitempty"`

	// LastRequestToken is the request token of the last operation that finished, and LastRequestError is its error,
	// or nil when it succeeded. A redelivered operation that already finished reports this result instead of polling
	// AWS again.
	LastRequestToken string           `json:"lastRequestToken,omitempty"`
	LastRequestError *v1.ErrorDetails `json:"lastRequestError,omitempty"`

	// Execution is the execution record work of the request that queued the operation RequestToken names, or nil
	// when that request was not bound to a record. The backend binds the operation to it only while its RequestToken
	// is still the record's. It grants nothing: the backend checks the record again first.
	Execution *AWSExecution `json:"execution,omitempty"`
}

// AWSResend is what UCP's worker needs to send a Cloud Control operation's call again. A create sends
// PendingLastApplied again. An update sends a patch the worker computes from a fresh read of the resource and
// PendingLastApplied, never the patch it sent before, which may not be safe to apply twice. A delete sends the AWS
// identifier.
type AWSResend struct {
	// RequestToken is the Cloud Control request of the last call the worker sent again, which the worker polls
	// instead of the operation's first request, RequestToken of the record. It stays the operation ID.
	RequestToken string `json:"requestToken,omitempty"`

	// Attempts is how many times the worker sent the call again.
	Attempts int `json:"attempts,omitempty"`

	// Since is when UCP queued the operation. The worker sends the call again only while the operation's timeout,
	// counted from then, leaves time for it.
	Since *time.Time `json:"since,omitempty"`
}

// AWSUnconfirmedCreate is a failed create that may have made a resource UCP can't find.
type AWSUnconfirmedCreate struct {
	// RequestToken is the Cloud Control request of the create.
	RequestToken string `json:"requestToken"`

	// Code is the error code AWS failed the request with, such as NetworkFailure.
	Code string `json:"code"`
}

// AWSExecution is the execution record work a queued AWS operation continues.
type AWSExecution struct {
	// RecordID is the execution record that approved the request.
	RecordID string `json:"recordId"`
	// Action is the approved AWS-plane action, such as aws.s3/bucket/write.
	Action string `json:"action"`
	// RequestToken is the operation the request queued.
	RequestToken string `json:"requestToken"`
}

// AWSFingerprints are keyed fingerprints of write-only property values, such as passwords. The values themselves are
// never stored.
type AWSFingerprints struct {
	// KeyID is the ID of the HMAC key that made every digest. A digest made with a different key cannot be checked.
	KeyID string `json:"keyId"`

	// Digests maps each write-only property path, such as MasterUserPassword, to the HMAC-SHA-256 of its value, made
	// by ucp_aws.FingerprintKey.Fingerprint. A write-only property inside array items, such as Users/*/Password, is
	// covered by a digest of the whole array, Users.
	Digests map[string]string `json:"digests"`

	// Partial means the digests may not cover every write-only value the resource has: UCP took the resource over, or
	// the record is older than fingerprints. A path with no digest then has an unknown value. Otherwise a path with no
	// digest was not set by the last deploy.
	Partial bool `json:"partial,omitempty"`

	// Unknown are the write-only property paths whose value UCP doesn't know and didn't send, such as a value that
	// can't change after create, which the template set after the key changed. A deploy reads them as unknown, and
	// doesn't compare their digest, which is the template's value, not AWS's. The digest stays for an older UCP, which
	// doesn't read Unknown and would otherwise send the value.
	Unknown []string `json:"unknown,omitempty"`
}

// ResourceTypeName returns the resource type of the record, such as AWS.EC2/VPC.
func (a *AWSResource) ResourceTypeName() string {
	return a.Type
}
