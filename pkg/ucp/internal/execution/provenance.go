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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// ErrNotAdmitted means a source-bound record's admission check failed, before
// or after the record was written.
var ErrNotAdmitted = errors.New("execution source record is not admitted")

// Admission is the caller's current policy for a source-bound approval, for
// example the namespace principal's effective permissions from role assignments.
// It must read current policy each time
// it is called and must not write.
type Admission func(context.Context, model.Approval) error

// CreateSourceRecord stores a root record bound to approval.Provenance. It is
// the only way to store provenance; the envelope is never changed afterwards.
// The caller must already have verified the source and authorized the work.
//
// admit runs before the write and again after it. If the second call fails,
// the record is revoked and an ErrNotAdmitted error is returned. This closes
// the race with RevokeNamespace without fencing, provided the policy owner
// publishes a narrowed policy before it calls RevokeNamespace: either the
// second admit sees the narrowed policy, or the revocation scan, which starts
// later, sees the record.
// IssueSource and DeriveDeleteOnly compose a live source check into admit.
// Object revocation must start after that live read can observe the deletion
// or ownership change, so the same publication rule covers RevokeObject.
//
// generation is the controller policy generation admit evaluates, at least as
// new as the policy admit reads (see AdvancePolicyGeneration). It is required
// for every record except a delete-only one, which carries none and must pass
// 0. It must equal the persisted generation before the write and still equal
// it after the second admit; otherwise the call fails with an error wrapping
// ErrStalePolicyGeneration, revoking the record if it was written. This keeps
// a replica holding an older in-process policy from issuing records once the
// host has advanced the generation, without fencing replicas.
func (s *Store) CreateSourceRecord(ctx context.Context, approval model.Approval, generation uint64, expiresAt time.Time, admit Admission) (*model.Record, string, error) {
	if approval.ParentRecordID != "" {
		return nil, "", invalid("nested execution records require CreateNestedRecord")
	}
	if approval.Provenance == nil {
		return nil, "", invalid("source-bound execution records require provenance")
	}
	if admit == nil {
		return nil, "", invalid("source-bound execution records require an admission check")
	}
	bound := model.PolicyBound(approval)
	if !bound && generation != 0 {
		return nil, "", invalid("delete-only execution records carry no policy generation")
	}
	if bound {
		if err := s.currentGeneration(ctx, generation); err != nil {
			return nil, "", err
		}
	}
	if err := admit(ctx, cloneApproval(approval)); err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrNotAdmitted, err)
	}
	record, etag, err := s.createRoot(ctx, approval, generation, expiresAt)
	if err != nil {
		return nil, "", err
	}
	if err := admit(ctx, cloneApproval(approval)); err != nil {
		if _, endErr := s.revoke(ctx, record.ID); endErr != nil {
			err = errors.Join(err, endErr)
		}
		return nil, "", fmt.Errorf("%w: source record persisted but admission revalidation failed: %w", ErrNotAdmitted, err)
	}
	if bound {
		if err := s.currentGeneration(ctx, generation); err != nil {
			if _, endErr := s.revoke(ctx, record.ID); endErr != nil {
				err = errors.Join(err, endErr)
			}
			return nil, "", fmt.Errorf("source record persisted but policy generation revalidation failed: %w", err)
		}
	}
	return record, etag, nil
}

// currentGeneration requires generation to be a valid generation equal to the
// persisted one. A missing generation object is generation 0, which admits
// nothing.
func (s *Store) currentGeneration(ctx context.Context, generation uint64) error {
	if !model.ValidPolicyGeneration(generation) {
		return fmt.Errorf("%w: policy-bound records require a generation in [1, %d], got %d",
			ErrStalePolicyGeneration, model.MaxPolicyGeneration, generation)
	}
	current, err := s.PolicyGeneration(ctx)
	if err != nil {
		return err
	}
	if current != generation {
		return fmt.Errorf("%w: requested %d, current %d", ErrStalePolicyGeneration, generation, current)
	}
	return nil
}

// RevokeNamespace ends the active source-bound records from a namespace that
// current policy no longer admits. It matches every record whose provenance
// names clusterID and either the namespace's name or its UID, across all
// source objects, nested records included. A matched record is revoked when
// its namespace identity differs from namespace (the namespace was recreated)
// or when allowed rejects its approval. allowed is not applied to delete-only
// records, so narrowing the namespace principal's role assignments does not by
// itself revoke cleanup records; those end only when the namespace identity
// changes or through RevokeObject.
//
// Each record is ended with EndRecord, so descendants and open operations are
// cancelled. A record created concurrently is handled by CreateSourceRecord's
// second admission check, provided the narrowed policy is published before
// this call. It returns the IDs of matched records it ended; a descendant the
// cascade already ended may be absent. Every match is attempted and errors are
// joined; the call is idempotent and safe to retry. A retry also completes the
// interrupted cascade of a matched record that is already ended.
func (s *Store) RevokeNamespace(ctx context.Context, clusterID string, namespace model.NamespaceKey, allowed func(model.Approval) bool) ([]string, error) {
	if allowed == nil {
		return nil, invalid("namespace revocation requires a policy predicate")
	}
	if err := model.ValidateNamespace(clusterID, namespace); err != nil {
		return nil, err
	}
	return s.revokeMatching(ctx, func(r *model.Record) bool {
		p := r.Approval.Provenance
		if p.ClusterID != clusterID || (p.Namespace.Name != namespace.Name && p.Namespace.UID != namespace.UID) {
			return false
		}
		if p.Namespace != namespace {
			return true
		}
		return !r.Approval.DeleteOnly && !allowed(cloneApproval(r.Approval))
	})
}

// RevokeObject ends every active record bound to an object in a namespace:
// records whose source, or any owner in whose verified chain, has uid. It is
// for object cleanup; namespace policy changes use RevokeNamespace. Like
// RevokeNamespace, it is safe to retry after a partial cascade failure.
func (s *Store) RevokeObject(ctx context.Context, clusterID string, namespace model.NamespaceKey, uid string) ([]string, error) {
	if err := model.ValidateNamespace(clusterID, namespace); err != nil {
		return nil, err
	}
	if _, err := model.RecordKey(uid); err != nil {
		return nil, invalid("object UID must be a canonical lowercase UUID")
	}
	return s.revokeMatching(ctx, func(r *model.Record) bool {
		p := r.Approval.Provenance
		if p.ClusterID != clusterID || p.Namespace != namespace {
			return false
		}
		return p.Source.UID == uid || slices.ContainsFunc(p.Owners, func(o model.ObjectKey) bool { return o.UID == uid })
	})
}

// FindActiveRecord returns an effectively active record whose approval equals
// approval exactly, or database.ErrNotFound. A policy-bound record issued
// under an older policy generation is not reused. When several match it returns
// the one that expires last.
func (s *Store) FindActiveRecord(ctx context.Context, approval model.Approval) (*model.Record, string, error) {
	want, err := json.Marshal(approval)
	if err != nil {
		return nil, "", err
	}
	var candidates []string
	if err := s.each(ctx, model.RecordType, func(obj database.Object) error {
		var r model.Record
		if err := obj.As(&r); err != nil {
			return nil
		}
		got, err := json.Marshal(r.Approval)
		if err == nil && r.Status == model.RecordActive && bytes.Equal(got, want) {
			candidates = append(candidates, r.ID)
		}
		return nil
	}); err != nil {
		return nil, "", err
	}
	var best *model.Record
	var bestETag string
	for _, id := range candidates {
		r, etag, err := s.GetRecord(ctx, id)
		if errors.Is(err, &database.ErrNotFound{}) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if _, err := s.checkEffective(ctx, r); errors.Is(err, ErrNotActive) {
			continue
		} else if err != nil {
			return nil, "", err
		}
		if err := s.checkPolicyGeneration(ctx, r); errors.Is(err, ErrNotActive) {
			continue
		} else if err != nil {
			return nil, "", err
		}
		if best == nil || r.ExpiresAt.After(best.ExpiresAt) {
			best, bestETag = r, etag
		}
	}
	if best == nil {
		return nil, "", &database.ErrNotFound{}
	}
	return best, bestETag, nil
}

// FindDeleteOnlyRecord returns an effectively active delete-only record of
// subject under source whose routes include route, or database.ErrNotFound.
// When several match it returns the one that expires last.
func (s *Store) FindDeleteOnlyRecord(ctx context.Context, source model.SourceRef, subject string, route model.ActionTarget) (*model.Record, string, error) {
	var candidates []string
	if err := s.each(ctx, model.RecordType, func(obj database.Object) error {
		var r model.Record
		if err := obj.As(&r); err != nil {
			return nil
		}
		a := r.Approval
		if r.Status == model.RecordActive && a.DeleteOnly && a.Provenance != nil && a.Provenance.Ref() == source &&
			a.Subject == subject && model.ContainsPair(a.Routes, route.Action, route.Target) {
			candidates = append(candidates, r.ID)
		}
		return nil
	}); err != nil {
		return nil, "", err
	}
	var best *model.Record
	var bestETag string
	for _, id := range candidates {
		r, etag, err := s.GetRecord(ctx, id)
		if errors.Is(err, &database.ErrNotFound{}) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if _, err := s.checkEffective(ctx, r); errors.Is(err, ErrNotActive) {
			continue
		} else if err != nil {
			return nil, "", err
		}
		if err := s.checkPolicyGeneration(ctx, r); errors.Is(err, ErrNotActive) {
			continue
		} else if err != nil {
			return nil, "", err
		}
		if best == nil || r.ExpiresAt.After(best.ExpiresAt) {
			best, bestETag = r, etag
		}
	}
	if best == nil {
		return nil, "", &database.ErrNotFound{}
	}
	return best, bestETag, nil
}

// revokeMatching scans stored records once and revokes each source-bound
// record that match accepts, completing the interrupted cascade of a matching
// record that is already ended. A record that cannot be decoded is reported as
// an error; the rest are still processed.
func (s *Store) revokeMatching(ctx context.Context, match func(*model.Record) bool) ([]string, error) {
	var matched []string
	var errs []error
	if err := s.each(ctx, model.RecordType, func(obj database.Object) error {
		var r model.Record
		if err := obj.As(&r); err != nil {
			errs = append(errs, fmt.Errorf("decode execution record %s: %w", obj.ID, err))
			return nil
		}
		if r.Approval.Provenance != nil && match(&r) {
			matched = append(matched, r.ID)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var ended []string
	for _, id := range matched {
		done, err := s.revoke(ctx, id)
		if done {
			ended = append(ended, id)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return ended, errors.Join(errs...)
}

// revoke ends an active record with EndRecord, retrying a concurrent write.
// It reports whether this call ended the record. An ended record keeps its
// terminal status, but its cascade is retried with CascadeEnd so a retry after
// a partial failure, including after a restart, cancels its open operations.
// A missing record is left as it is.
func (s *Store) revoke(ctx context.Context, id string) (bool, error) {
	for range cancelAttempts {
		r, etag, err := s.GetRecord(ctx, id)
		if errors.Is(err, &database.ErrNotFound{}) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if r.Status != model.RecordActive {
			return false, s.CascadeEnd(ctx, id)
		}
		newETag, err := s.EndRecord(ctx, id, etag, model.RecordRevoked)
		switch {
		case err == nil:
			return true, nil
		case newETag != "":
			// Ended, but the cascade failed; Cleanup or CascadeEnd completes it.
			return true, err
		case errors.Is(err, ErrNotActive):
			return false, s.CascadeEnd(ctx, id)
		case !errors.Is(err, &database.ErrConcurrency{}):
			return false, err
		}
	}
	return false, fmt.Errorf("revoke execution record %s: %w", id, &database.ErrConcurrency{})
}

// cloneApproval gives callbacks a copy they cannot use to alter stored state.
func cloneApproval(a model.Approval) model.Approval {
	a.Actions = slices.Clone(a.Actions)
	a.Targets = slices.Clone(a.Targets)
	a.Bounds = slices.Clone(a.Bounds)
	a.Routes = slices.Clone(a.Routes)
	a.Bodies = slices.Clone(a.Bodies)
	for i := range a.Bodies {
		a.Bodies[i].SecurePaths = slices.Clone(a.Bodies[i].SecurePaths)
		a.Bodies[i].Slots = slices.Clone(a.Bodies[i].Slots)
		for j := range a.Bodies[i].Slots {
			a.Bodies[i].Slots[j].Parts = slices.Clone(a.Bodies[i].Slots[j].Parts)
		}
	}
	if a.Recipe != nil {
		recipe := *a.Recipe
		a.Recipe = &recipe
	}
	if a.QueueWaitLimit != nil {
		limit := *a.QueueWaitLimit
		a.QueueWaitLimit = &limit
	}
	if a.Provenance != nil {
		p := *a.Provenance
		p.Owners = slices.Clone(p.Owners)
		if p.Snapshot != nil {
			snapshot := *p.Snapshot
			p.Snapshot = &snapshot
		}
		if p.Audit != nil {
			audit := *p.Audit
			p.Audit = &audit
		}
		a.Provenance = &p
	}
	return a
}
