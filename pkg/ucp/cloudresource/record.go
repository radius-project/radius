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
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
)

// Record is UCP's record of one cloud resource it deploys. It is stored under the resource ID that ends in the alias
// the template sets, such as /planes/gcp/gcp/projects/contoso-dev/locations/us-central1/providers/GCP.PubSub/Topic/jobs.
// The record is internal to UCP: a GET of the resource still reads the cloud.
//
// The fields are the alias lifecycle fields of pkg/ucp/datamodel.AWSResource without the AWS Cloud Control ones.
type Record struct {
	// ID, name (the alias), type, and provisioningState. Provisioning, Updating, and Deleting mean an operation is in
	// progress. Accepted means UCP saved the record before calling the cloud, and nothing polls the operation yet.
	v1.BaseResource

	// Properties are the properties of the record.
	Properties RecordProperties `json:"properties"`
}

// RecordProperties are the properties of a Record.
type RecordProperties struct {
	// Owner is who deploys this alias. A PUT or DELETE from a different owner fails with 409.
	Owner string `json:"owner"`

	// Identifier is what the cloud finds the resource by, such as a GCP resource ID. It is saved before the create when
	// the properties give it, and when the create returns it otherwise (Schema.ServerAssignedName).
	Identifier string `json:"identifier,omitempty"`

	// LastApplied is the properties from the last successful deploy, without write-only values. A property in it that
	// the template no longer sets is cleared in the cloud. It is nil until a deploy succeeds, including after UCP takes
	// over a resource, and it is saved without omitempty so an empty map stays distinct from nil.
	LastApplied map[string]any `json:"lastApplied"`

	// PendingLastApplied holds the new last-applied properties while an operation is in progress. UCP saves it before
	// it calls the cloud. It becomes LastApplied when the operation succeeds.
	PendingLastApplied map[string]any `json:"pendingLastApplied"`

	// Fingerprints and PendingFingerprints are the fingerprints of the write-only values of the last successful
	// deploy, and of the deploy in progress.
	Fingerprints        *Fingerprints `json:"fingerprints,omitempty"`
	PendingFingerprints *Fingerprints `json:"pendingFingerprints,omitempty"`

	// PendingOperation is the operation in progress: CREATE, UPDATE, or DELETE.
	PendingOperation Operation `json:"pendingOperation,omitempty"`

	// OperationID is the ID of UCP's async operation that polls PendingOperation, saved once the cloud accepted the
	// call. A worker that finds another ID on the record leaves the operation alone. A record whose operation is
	// pending without an OperationID was reserved, and the next request finds out whether the cloud got the call.
	OperationID string `json:"operationId,omitempty"`

	// OperationToken is what the handler's start call returned for Progress (Started.Token), such as the name of a
	// google.longrunning.Operation.
	OperationToken string `json:"operationToken,omitempty"`

	// SteppedOn is true once the worker saved a next step of PendingOperation, so its first call is done: a create
	// that fails after it may have made the resource, whatever the step's outcome.
	SteppedOn bool `json:"steppedOn,omitempty"`

	// OperationStartedAt is when UCP started PendingOperation.
	OperationStartedAt *time.Time `json:"operationStartedAt,omitempty"`

	// LastOperationID is the ID of the last operation the worker finished, so a redelivered operation reports its
	// result instead of polling again.
	LastOperationID string `json:"lastOperationId,omitempty"`

	// LastError is the error of the last operation that failed, or nil.
	LastError *v1.ErrorDetails `json:"lastError,omitempty"`

	// ClientToken is a UUID UCP saves before the first create and clears when it finishes. While it is set, the first
	// create hasn't finished, and the next request sends it again with the same token (see Recovery).
	ClientToken string `json:"clientToken,omitempty"`

	// UpdateToken is a UUID UCP saves before the first call of an update, the same on every attempt of that update.
	UpdateToken string `json:"updateToken,omitempty"`

	// CreateIntentAt is when UCP saved the intent to create, with ClientToken. A resource the cloud made before it
	// can't be this alias's create.
	CreateIntentAt *time.Time `json:"createIntentAt,omitempty"`

	// UpdateDigest is a digest of the change UpdateToken was made for. A deploy that sends another change gets a new
	// token.
	UpdateDigest string `json:"updateDigest,omitempty"`
}

// Fingerprints are keyed fingerprints of write-only property values, such as passwords. The values themselves are
// never stored. They follow pkg/ucp/datamodel.AWSFingerprints.
type Fingerprints struct {
	// KeyID is the ID of the HMAC key that made every digest.
	KeyID string `json:"keyId"`

	// Digests maps each write-only property path to the HMAC-SHA-256 of its value (see FingerprintKey).
	Digests map[string]string `json:"digests"`

	// Partial means the digests may not cover every write-only value the resource has, such as after UCP took the
	// resource over. A path with no digest then has an unknown value.
	Partial bool `json:"partial,omitempty"`
}

// ResourceTypeName returns the resource type of the record, such as GCP.Storage/Bucket.
func (r *Record) ResourceTypeName() string {
	return r.Type
}
