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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// StaleAfter is how long an operation in progress can go without a save before UCP treats it as stale: no worker
// polls it, because UCP stopped before it queued the operation or the worker stopped. The worker saves the record at
// least every HeartbeatInterval while it polls.
var StaleAfter = 10 * time.Minute

// HeartbeatInterval is how often the worker saves the record while it polls the cloud.
var HeartbeatInterval = 2 * time.Minute

// Now returns the current time. Tests replace it.
var Now = time.Now

// Store reads and writes records in UCP's data store.
type Store struct {
	db database.Client
}

// NewStore creates a Store.
func NewStore(db database.Client) *Store {
	return &Store{db: db}
}

// Get returns the record stored under id and its ETag, or nil when there is none. A failed read is an error, never
// "no record", because UCP would then create a duplicate.
func (s *Store) Get(ctx context.Context, id resources.ID) (*Record, string, error) {
	obj, err := s.db.Get(ctx, id.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, "", nil
	} else if err != nil {
		return nil, "", fmt.Errorf("failed to read the record of %s: %w", id.String(), err)
	}
	rec := &Record{}
	if err := convert(obj.Data, rec); err != nil {
		return nil, "", fmt.Errorf("failed to read the record of %s: %w", id.String(), err)
	}
	return rec, obj.ETag, nil
}

// Save writes a record and returns its new ETag. etag is the ETag the record was read with, and the write fails with
// database.ErrConcurrency when the record changed since. An empty etag means the record is new, and the write fails
// with database.ErrConcurrency when another request saved one first, so two first deploys of an alias never both
// create a resource. Save sets systemData.lastModifiedAt, which tells a running operation from a stale one.
func (s *Store) Save(ctx context.Context, rec *Record, etag string) (string, error) {
	rec.SystemData.LastModifiedAt = Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{}
	if err := convert(rec, &data); err != nil {
		return "", err
	}
	obj := &database.Object{Metadata: database.Metadata{ID: rec.ID}, Data: data}
	opt := database.WithCreateOnly()
	if etag != "" {
		opt = database.WithETag(etag)
	}
	if err := s.db.Save(ctx, obj, opt); err != nil {
		return "", err
	}
	return obj.ETag, nil
}

// DeleteIfUnchanged removes the record stored under id when its ETag is still etag.
func (s *Store) DeleteIfUnchanged(ctx context.Context, id resources.ID, etag string) error {
	err := s.db.Delete(ctx, id.String(), database.WithETag(etag))
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	}
	return err
}

// Touch saves the record unchanged, so its lastModifiedAt moves forward and the operation doesn't look stale. A
// record that changed or was removed meanwhile is left alone.
func (s *Store) Touch(ctx context.Context, id resources.ID) error {
	rec, etag, err := s.Get(ctx, id)
	if err != nil || rec == nil {
		return err
	}
	_, err = s.Save(ctx, rec, etag)
	if errors.Is(err, &database.ErrConcurrency{}) {
		return nil
	}
	return err
}

// FindByIdentifier returns the resource ID of another alias whose record has the identifier, for the same type as id,
// in the type's identity scope, or "" when there is none. UCP calls it before it takes over a resource or creates one
// whose identifier the properties give, so two aliases never manage the same cloud resource. With an identity scope
// such as project, the search covers every location of id's project, and with plane, every project.
func (s *Store) FindByIdentifier(ctx context.Context, id resources.ID, scope Scope, identifier string, identityScope IdentityScope) (string, error) {
	if identifier == "" {
		return "", nil
	}
	query := database.Query{
		RootScope:    scope.String(),
		ResourceType: id.Type(),
		Filters:      []database.QueryFilter{{Field: "properties.identifier", Value: identifier}},
	}
	if segment := identityScope.SegmentType(); segment != "" {
		query.RootScope, query.ScopeRecursive = scope.Through(segment), true
	} else if identityScope == IdentityScopePlane {
		query.RootScope, query.ScopeRecursive = scope.Plane(), true
	}
	token := ""
	for {
		opts := []database.QueryOptions{}
		if token != "" {
			opts = append(opts, database.WithPaginationToken(token))
		}
		result, err := s.db.Query(ctx, query, opts...)
		if err != nil {
			return "", fmt.Errorf("failed to search the records for the cloud resource %q: %w", identifier, err)
		}
		for _, item := range result.Items {
			if !strings.EqualFold(item.ID, id.String()) {
				return item.ID, nil
			}
		}
		if result.PaginationToken == "" {
			return "", nil
		}
		token = result.PaginationToken
	}
}

// List returns the records of id's type in scope.
func (s *Store) List(ctx context.Context, scope Scope, resourceType string) ([]*Record, error) {
	out := []*Record{}
	token := ""
	for {
		opts := []database.QueryOptions{}
		if token != "" {
			opts = append(opts, database.WithPaginationToken(token))
		}
		result, err := s.db.Query(ctx, database.Query{RootScope: scope.String(), ResourceType: resourceType}, opts...)
		if err != nil {
			return nil, err
		}
		for _, item := range result.Items {
			rec := &Record{}
			if err := convert(item.Data, rec); err != nil {
				return nil, fmt.Errorf("failed to read the record of %s: %w", item.ID, err)
			}
			out = append(out, rec)
		}
		if result.PaginationToken == "" {
			return out, nil
		}
		token = result.PaginationToken
	}
}

// NewRecord returns an empty record for the resource id.
func NewRecord(id resources.ID, owner string) *Record {
	rec := &Record{}
	rec.ID = id.String()
	rec.Name = id.Name()
	rec.Type = id.Type()
	rec.Properties.Owner = owner
	return rec
}

// IsRunning reports whether the record shows an operation in progress. A running operation can still be stale.
func (r *Record) IsRunning() bool {
	switch r.ProvisioningState() {
	case v1.ProvisioningStateProvisioning, v1.ProvisioningStateUpdating, v1.ProvisioningStateDeleting:
		return true
	default:
		return false
	}
}

// IsStale reports whether nothing has saved the record for StaleAfter.
func (r *Record) IsStale() bool {
	last, err := time.Parse(time.RFC3339Nano, r.SystemData.LastModifiedAt)
	return err != nil || Now().Sub(last) > StaleAfter
}

// intentAt returns when UCP saved the intent to create, or the zero time when the record predates it.
func (r *Record) intentAt() time.Time {
	if r.Properties.CreateIntentAt == nil {
		return time.Time{}
	}
	return *r.Properties.CreateIntentAt
}

// IsFirstCreate reports whether the record's first create has not finished.
func (r *Record) IsFirstCreate() bool {
	return r.Properties.ClientToken != ""
}

// stateOf returns the provisioning state of a record with op in progress.
func stateOf(op Operation) v1.ProvisioningState {
	switch op {
	case OperationCreate:
		return v1.ProvisioningStateProvisioning
	case OperationDelete:
		return v1.ProvisioningStateDeleting
	default:
		return v1.ProvisioningStateUpdating
	}
}

// clearOperation forgets the operation in progress, and its pending values.
func (r *Record) clearOperation() {
	r.Properties.PendingOperation = ""
	r.Properties.OperationID = ""
	r.Properties.OperationToken = ""
	r.Properties.SteppedOn = false
	r.Properties.OperationStartedAt = nil
	r.Properties.PendingLastApplied = nil
	r.Properties.PendingFingerprints = nil
}

// applyPending makes the pending values last-applied, after the operation succeeded.
func (r *Record) applyPending() {
	r.Properties.LastApplied = r.Properties.PendingLastApplied
	r.Properties.Fingerprints = r.Properties.PendingFingerprints
	r.Properties.ClientToken = ""
	r.Properties.CreateIntentAt = nil
	r.Properties.UpdateToken = ""
	r.Properties.UpdateDigest = ""
	r.Properties.LastError = nil
	r.clearOperation()
	r.SetProvisioningState(v1.ProvisioningStateSucceeded)
}

// settle sets the record's values after its operation failed with outcome (see Outcome), and records failure.
func (r *Record) settle(outcome Outcome, failure *v1.ErrorDetails) {
	switch outcome {
	case OutcomeApplied:
		r.Properties.LastApplied = r.Properties.PendingLastApplied
		r.Properties.Fingerprints = r.Properties.PendingFingerprints
	case OutcomeRejected:
	default:
		// The cloud may have applied any of the pending values, so the record owns the union of both: a later deploy
		// that leaves one out clears it. A write-only value with a pending fingerprint is unknown now.
		if r.Properties.PendingLastApplied != nil {
			merged := map[string]any{}
			for k, v := range r.Properties.LastApplied {
				merged[k] = v
			}
			for k, v := range r.Properties.PendingLastApplied {
				merged[k] = v
			}
			r.Properties.LastApplied = merged
		}
		if r.Properties.PendingFingerprints != nil {
			r.Properties.Fingerprints = &Fingerprints{KeyID: r.Properties.PendingFingerprints.KeyID, Digests: map[string]string{}, Partial: true}
		}
	}
	if outcome != OutcomeUnknown {
		// After an unknown outcome the key stays, so sending the same change again can't apply it twice.
		r.Properties.UpdateToken = ""
		r.Properties.UpdateDigest = ""
	}
	r.Properties.LastError = failure
	r.clearOperation()
	r.SetProvisioningState(v1.ProvisioningStateFailed)
}

// AliasOf returns the alias of a resource ID, its last segment.
func AliasOf(resourceID string) string {
	return resourceID[strings.LastIndex(resourceID, "/")+1:]
}

func convert(in any, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
