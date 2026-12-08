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

package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/radius-project/radius/pkg/components/database"
)

// PolicyGenerationType stores the single controller policy generation.
const PolicyGenerationType = "UCP.Internal/executionPolicyGeneration"

// policyGenerationID is the fixed ID of the only policy generation object.
const policyGenerationID = "8d2b6f41-7c3e-4a95-b0d8-2e6f9c1a4b73"

// MaxPolicyGeneration keeps generations exact in JSON numbers.
const MaxPolicyGeneration uint64 = 1 << 53

// ErrStalePolicyGeneration means a controller policy generation is older than
// the persisted one: a source-bound record issued under it, or an advance to
// it, would act on policy that has since changed.
var ErrStalePolicyGeneration = errors.New("execution policy generation is stale")

// StoredPolicyGeneration is the persisted, monotonic controller policy
// generation. The controller host advances it before it publishes a changed
// namespace policy.
type StoredPolicyGeneration struct {
	ID         string `json:"id"`
	Generation uint64 `json:"generation"`
}

// PolicyGenerationKey returns the storage key of the policy generation.
func PolicyGenerationKey() string {
	k, _ := key(PolicyGenerationType, policyGenerationID)
	return k
}

// NewPolicyGeneration returns the stored form of generation.
func NewPolicyGeneration(generation uint64) StoredPolicyGeneration {
	return StoredPolicyGeneration{ID: policyGenerationID, Generation: generation}
}

// ValidPolicyGeneration reports whether generation can be published.
func ValidPolicyGeneration(generation uint64) bool {
	return generation >= 1 && generation <= MaxPolicyGeneration
}

// ReadPolicyGeneration returns the stored generation and its ETag. A missing
// object is database.ErrNotFound and a malformed one, including one without an
// ETag, database.ErrInvalid.
func ReadPolicyGeneration(ctx context.Context, db database.Client) (uint64, string, error) {
	obj, err := db.Get(ctx, PolicyGenerationKey())
	if err != nil {
		return 0, "", fmt.Errorf("read execution policy generation: %w", err)
	}
	if obj.ETag == "" {
		return 0, "", &database.ErrInvalid{Message: "execution policy generation has no ETag"}
	}
	var stored StoredPolicyGeneration
	if err := decode(obj.Data, &stored); err != nil {
		return 0, "", &database.ErrInvalid{Message: "decode execution policy generation: " + err.Error()}
	}
	if stored.ID != policyGenerationID || !ValidPolicyGeneration(stored.Generation) {
		return 0, "", &database.ErrInvalid{Message: "execution policy generation is malformed"}
	}
	return stored.Generation, obj.ETag, nil
}

// CheckPolicyGeneration returns ErrStalePolicyGeneration when r is a
// policy-bound record not issued under current. Policy-bound records are
// source-bound and not delete-only; a record without a generation predates
// generations and is stale. Other records carry no generation and pass.
func CheckPolicyGeneration(r *Record, current uint64) error {
	if !PolicyBound(r.Approval) {
		return nil
	}
	if r.PolicyGeneration == 0 || r.PolicyGeneration != current {
		return fmt.Errorf("%w: record generation %d, current %d", ErrStalePolicyGeneration, r.PolicyGeneration, current)
	}
	return nil
}

// PolicyBound reports whether records for a carry a policy generation.
// Delete-only records are exempt: their authority is re-derived from the
// inventory at every admission and must survive a narrowed mapping.
func PolicyBound(a Approval) bool {
	return a.Provenance != nil && !a.DeleteOnly
}
