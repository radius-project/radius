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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/apiserverstore"
	ucpv1alpha1 "github.com/radius-project/radius/pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/database/postgres"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func approval() model.Approval {
	return model.Approval{
		Subject: "user", Submitter: "deployment-engine.radius-system.svc",
		Application: "/app", Environment: "/env", Actions: []string{"write"}, Targets: []string{"/resource"},
		Bounds:         []model.ActionTarget{{Action: "write", Target: "/resource"}},
		Routes:         []model.ActionTarget{{Action: "write", Target: "/resource"}},
		TemplateDigest: "sha256:approved", Recipe: &model.RecipeReference{Reference: "registry/recipe@sha256:pinned"},
	}
}

func operation() model.OperationApproval {
	input := model.Input{Method: "PUT", Path: "/resource", APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{}}`)}
	approval, err := model.BindInput("/resource", "write", "dynamic-rp.radius-system.svc", input)
	if err != nil {
		panic(err)
	}
	return approval
}

func TestCreateOperationRequiresCanonicalBinding(t *testing.T) {
	s, _ := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	for name, mutate := range map[string]func(*model.OperationApproval){
		"legacy opaque hash":     func(a *model.OperationApproval) { a.InputHash = "canonical-input-contract-pending" },
		"empty hash":             func(a *model.OperationApproval) { a.InputHash = "" },
		"noncanonical component": func(a *model.OperationApproval) { a.AssignedComponent = "dynamic-rp" },
		"ambiguous resource":     func(a *model.OperationApproval) { a.ResourceID = "/planes/../resource" },
		"empty action":           func(a *model.OperationApproval) { a.Action = " " },
	} {
		bound := operation()
		mutate(&bound)
		_, _, err := s.CreateOperation(t.Context(), r.ID, etag, bound)
		require.ErrorIs(t, err, &database.ErrInvalid{}, name)
	}
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	require.Equal(t, model.Envelope{RecordID: r.ID, OperationID: op.ID}, op.Envelope())
}

func TestCreateOperationRequiresApprovedPair(t *testing.T) {
	for _, pairs := range [][]model.ActionTarget{
		nil,
		{{Action: "write", Target: "/other"}},
		{{Action: "delete", Target: "/resource"}},
		{{Action: "write", Target: "/other"}, {Action: "delete", Target: "/resource"}},
	} {
		s, _ := fixture(t)
		a := approval()
		a.Actions = append(a.Actions, "delete")
		a.Targets = append(a.Targets, "/other")
		a.Bounds = pairs
		a.Routes = nil
		r, etag, err := s.CreateRecord(t.Context(), a, time.Time{})
		require.NoError(t, err)
		op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
		require.Nil(t, op)
		require.ErrorIs(t, err, model.ErrOutsideBounds)
	}
}

func TestCreateRecordRequiresRoutesInBounds(t *testing.T) {
	for _, pairs := range [][]model.ActionTarget{
		nil,
		{{Action: "write", Target: "/other"}},
	} {
		s, _ := fixture(t)
		a := approval()
		a.Targets = append(a.Targets, "/other")
		a.Bounds = pairs
		a.Routes = []model.ActionTarget{{Action: "write", Target: "/resource"}}
		_, _, err := s.CreateRecord(t.Context(), a, time.Time{})
		require.ErrorIs(t, err, &database.ErrInvalid{})
	}
}

func fixture(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	db := inmemory.NewClient()
	_, err := model.ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	return NewStore(db, func() time.Time { return now }), &now
}

func TestRecordLifecycle(t *testing.T) {
	for _, status := range []model.RecordStatus{model.RecordClosed, model.RecordRevoked, model.RecordExpired} {
		t.Run(string(status), func(t *testing.T) {
			s, now := fixture(t)
			r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			require.Equal(t, now.Add(24*time.Hour), r.ExpiresAt)
			if status == model.RecordExpired {
				*now = r.ExpiresAt
			}
			newETag, err := s.EndRecord(t.Context(), r.ID, etag, status)
			require.NoError(t, err)
			require.NotEmpty(t, newETag)
			_, err = s.EndRecord(t.Context(), r.ID, newETag, model.RecordActive)
			require.Error(t, err)
			_, _, err = s.CreateOperation(t.Context(), r.ID, newETag, operation())
			require.Error(t, err)
			got, _, err := s.GetRecord(t.Context(), r.ID)
			require.NoError(t, err)
			require.Equal(t, r.Approval, got.Approval)
			require.Equal(t, r.ExpiresAt, got.ExpiresAt)
			require.Equal(t, *now, *got.EndedAt)
		})
	}
}

func TestOperationLifecycleAndDuplicate(t *testing.T) {
	for _, status := range []model.OperationStatus{model.OperationSucceeded, model.OperationFailed, model.OperationCancelled} {
		t.Run(string(status), func(t *testing.T) {
			s, _ := fixture(t)
			r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			op, etag, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
			require.NoError(t, err)
			_, err = s.TransitionOperation(t.Context(), r.ID, op.ID, etag, model.OperationRunning, nil)
			require.ErrorIs(t, err, &database.ErrInvalid{}, "running requires a claim")
			c, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, routedWork(), DefaultLeaseDuration)
			require.NoError(t, err)
			etag = c.ETag
			result := json.RawMessage(`{"result":"retained"}`)
			etag, err = s.TransitionOperation(t.Context(), r.ID, op.ID, etag, status, result)
			require.NoError(t, err)
			snapshot, err := s.GetOperation(t.Context(), r.ID, op.ID)
			require.NoError(t, err)
			require.Equal(t, status, snapshot.Operation.Status)
			require.JSONEq(t, string(result), string(snapshot.Operation.Result))
			require.Equal(t, op.Approval, snapshot.Operation.Approval)
			_, err = s.TransitionOperation(t.Context(), r.ID, op.ID, etag, model.OperationRunning, nil)
			require.Error(t, err)
			_, err = s.GetOperation(t.Context(), r.ID, "00000000-0000-0000-0000-000000000001")
			require.ErrorIs(t, err, &database.ErrNotFound{})
		})
	}
}

func TestExpiryAndInvalidTransitions(t *testing.T) {
	s, now := fixture(t)
	r, recordETag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	op, opETag, err := s.CreateOperation(t.Context(), r.ID, recordETag, operation())
	require.NoError(t, err)
	_, err = s.EndRecord(t.Context(), r.ID, recordETag, model.RecordExpired)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, err = s.TransitionOperation(t.Context(), r.ID, op.ID, opETag, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	*now = r.ExpiresAt
	_, err = s.TransitionOperation(t.Context(), r.ID, op.ID, opETag, model.OperationRunning, nil)
	require.ErrorIs(t, err, ErrNotActive)
	_, _, err = s.CreateOperation(t.Context(), r.ID, recordETag, operation())
	require.ErrorIs(t, err, ErrNotActive)
}

func TestConcurrentMutation(t *testing.T) {
	s, _ := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			_, err := s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	success, conflict := 0, 0
	for err := range errs {
		if err == nil {
			success++
		} else if errors.Is(err, &database.ErrConcurrency{}) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	require.Equal(t, 1, success)
	require.Equal(t, 1, conflict)
}

func TestCleanupRetention(t *testing.T) {
	for _, status := range []model.RecordStatus{model.RecordClosed, model.RecordRevoked, model.RecordExpired} {
		t.Run(string(status), func(t *testing.T) {
			s, now := fixture(t)
			r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
			require.NoError(t, err)
			if status == model.RecordExpired {
				*now = r.ExpiresAt // Expiry need not have been materialized.
			} else {
				_, err = s.EndRecord(t.Context(), r.ID, etag, status)
				require.NoError(t, err)
			}
			*now = now.Add(7*24*time.Hour - time.Nanosecond)
			require.NoError(t, s.Cleanup(t.Context()))
			_, err = s.GetOperation(t.Context(), r.ID, op.ID)
			require.NoError(t, err)
			*now = now.Add(time.Nanosecond)
			require.NoError(t, s.Cleanup(t.Context()))
			_, _, err = s.GetRecord(t.Context(), r.ID)
			require.ErrorIs(t, err, &database.ErrNotFound{})
			_, err = s.GetOperation(t.Context(), r.ID, op.ID)
			require.ErrorIs(t, err, &database.ErrNotFound{})
			require.NoError(t, s.Cleanup(t.Context()))
		})
	}
}

func TestInvalidCreation(t *testing.T) {
	s, now := fixture(t)
	for _, mutate := range []func(*model.Approval){
		func(a *model.Approval) { a.Subject = "" },
		func(a *model.Approval) { a.Submitter = "" },
		func(a *model.Approval) { a.Application, a.Provenance = "", &model.Provenance{} },
		func(a *model.Approval) { a.Environment, a.Provenance = "", &model.Provenance{} },
		func(a *model.Approval) { a.Environments = []string{"/other"} },
		func(a *model.Approval) { a.Environments = []string{a.Environment, "/other"} },
		func(a *model.Approval) { a.Applications = []string{"/a", "/A"} },
		func(a *model.Approval) { a.CloudEnvironment = a.Environment },
		func(a *model.Approval) {
			a.Environment, a.Environments, a.CloudEnvironment = "", []string{"/e", "/f"}, "/g"
		},
		func(a *model.Approval) { a.Actions = nil },
		func(a *model.Approval) { a.Targets = []string{""} },
		func(a *model.Approval) { a.TemplateDigest = "" },
		func(a *model.Approval) { a.ExpansionDigest = "sha256:ABC" },
		func(a *model.Approval) { a.PropertyReferences = []model.PropertyReference{} },
		func(a *model.Approval) {
			a.PropertyReferences = []model.PropertyReference{{Source: "/a", Target: "/b"}}
		},
		func(a *model.Approval) {
			ref := model.PropertyReference{Source: "/a", Path: "properties.b", Target: "/b"}
			a.PropertyReferences = []model.PropertyReference{ref, ref}
		},
		func(a *model.Approval) {
			a.PropertyReferences = make([]model.PropertyReference, model.MaxPropertyReferences+1)
			for i := range a.PropertyReferences {
				a.PropertyReferences[i] = model.PropertyReference{Source: "/a", Path: fmt.Sprintf("properties[%d]", i), Target: "/b"}
			}
		},
		func(a *model.Approval) { a.ParentRecordID = "../escape" },
		func(a *model.Approval) { a.PlannedAzureEnvironments = []string{"/other"} },
		func(a *model.Approval) {
			a.Environment, a.Environments, a.PlannedAzureEnvironments = "", []string{"/e", "/f"}, []string{"/f", "/e"}
		},
		func(a *model.Approval) {
			a.Environment, a.Environments, a.PlannedAzureEnvironments = "", []string{"/e", "/f"}, []string{"/e", "/e"}
		},
		func(a *model.Approval) { a.KubernetesNamespaces = []string{"b", "a"} },
		func(a *model.Approval) { a.KubernetesNamespaces = []string{"a", "a"} },
		func(a *model.Approval) { a.KubernetesNamespaces = []string{"Dev"} },
		func(a *model.Approval) {
			a.KubernetesNamespaces, a.Environment, a.Provenance = []string{"dev"}, "", &model.Provenance{}
		},
	} {
		a := approval()
		mutate(&a)
		_, _, err := s.CreateRecord(t.Context(), a, time.Time{})
		require.Error(t, err)
	}
	_, _, err := s.CreateRecord(t.Context(), approval(), *now)
	require.Error(t, err)

	namespaced := approval()
	namespaced.KubernetesNamespaces = []string{"dev", "prod"}
	_, _, err = s.CreateRecord(t.Context(), namespaced, time.Time{})
	require.NoError(t, err)

	environmentOnly := approval()
	environmentOnly.Application = ""
	_, _, err = s.CreateRecord(t.Context(), environmentOnly, time.Time{})
	require.NoError(t, err, "a deployment of only an environment has no application")

	multiple := approval()
	multiple.Application, multiple.Environment = "", ""
	multiple.Applications, multiple.Environments = []string{"/a", "/b"}, []string{"/e", "/f"}
	_, _, err = s.CreateRecord(t.Context(), multiple, time.Time{})
	require.NoError(t, err, "a deployment may name several applications and environments")

	multiple.CloudEnvironment = "/f"
	_, _, err = s.CreateRecord(t.Context(), multiple, time.Time{})
	require.NoError(t, err, "raw cloud work of several environments uses the one its providerConfig selected")

	multiple.PlannedAzureEnvironments = []string{"/e", "/f"}
	_, _, err = s.CreateRecord(t.Context(), multiple, time.Time{})
	require.NoError(t, err, "a deployment may write several environments that declare Azure")

	unscoped := approval()
	unscoped.Application, unscoped.Environment = "", ""
	_, _, err = s.CreateRecord(t.Context(), unscoped, time.Time{})
	require.NoError(t, err, "a deployment may name no application or environment")
}

func TestRecordQueueWaitLimitPersistence(t *testing.T) {
	backends := map[string]func(*testing.T) database.Client{
		"inmemory": func(t *testing.T) database.Client {
			return inmemory.NewClient()
		},
		"apiserver": func(t *testing.T) database.Client {
			scheme := runtime.NewScheme()
			require.NoError(t, ucpv1alpha1.AddToScheme(scheme))
			kube := fake.NewClientBuilder().WithScheme(scheme).Build()
			return apiserverstore.NewAPIServerClient(kube, "radius-system")
		},
	}
	for backend, newClient := range backends {
		t.Run(backend, func(t *testing.T) {
			for _, writer := range []string{"create", "save"} {
				t.Run(writer, func(t *testing.T) {
					for _, tc := range []struct {
						name  string
						limit time.Duration
						valid bool
					}{
						{name: "exact boundary", limit: 1 << 53, valid: true},
						{name: "above boundary", limit: 1<<53 + 1},
						{name: "maximum duration", limit: 1<<63 - 1},
					} {
						t.Run(tc.name, func(t *testing.T) {
							db := newClient(t)
							now := time.Now().UTC()
							s := NewStore(db, func() time.Time { return now })
							a := approval()
							a.QueueWaitLimit = &tc.limit
							var r *model.Record
							var etag string
							var err error
							if writer == "create" {
								r, etag, err = s.CreateRecord(t.Context(), a, time.Time{})
							} else {
								r = &model.Record{
									ID: "00000000-0000-0000-0000-000000000001", Approval: a,
									CreatedAt: now, ExpiresAt: now.Add(DefaultLifetime), Status: model.RecordActive,
								}
								key, keyErr := model.RecordKey(r.ID)
								require.NoError(t, keyErr)
								etag, err = s.save(t.Context(), key, r, database.WithCreateOnly())
							}
							if !tc.valid {
								require.ErrorIs(t, err, &database.ErrInvalid{})
								require.Contains(t, err.Error(), "queue wait limit must not exceed 9007199254740992 nanoseconds")
								require.Empty(t, etag)
								page, queryErr := db.Query(t.Context(), database.Query{
									RootScope: model.RootScope, ResourceType: model.RecordType,
								})
								require.NoError(t, queryErr)
								require.Empty(t, page.Items, "invalid limits must be rejected before persistence")
								return
							}
							require.NoError(t, err)
							got, _, err := s.GetRecord(t.Context(), r.ID)
							require.NoError(t, err)
							require.NotNil(t, got.Approval.QueueWaitLimit)
							require.Equal(t, tc.limit, *got.Approval.QueueWaitLimit)
							_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
							require.NoError(t, err)
							got, _, err = s.GetRecord(t.Context(), r.ID)
							require.NoError(t, err)
							require.Equal(t, model.RecordRevoked, got.Status)
							require.Equal(t, tc.limit, *got.Approval.QueueWaitLimit)
						})
					}
				})
			}
		})
	}
}

// Hooks interleave lifecycle changes at the actual database boundary.
type hookDB struct {
	database.Client
	afterSave    func()
	beforeDelete func()
}

func (d *hookDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if err := d.Client.Save(ctx, obj, opts...); err != nil {
		return err
	}
	if d.afterSave != nil {
		hook := d.afterSave
		d.afterSave = nil
		hook()
	}
	return nil
}

func (d *hookDB) Delete(ctx context.Context, id string, opts ...database.DeleteOptions) error {
	if d.beforeDelete != nil {
		hook := d.beforeDelete
		d.beforeDelete = nil
		hook()
	}
	return d.Client.Delete(ctx, id, opts...)
}

func TestCreateOperationRacesRevocation(t *testing.T) {
	db := &hookDB{Client: inmemory.NewClient()}
	now := time.Now().UTC()
	s := NewStore(db, func() time.Time { return now })
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	db.afterSave = func() {
		_, err := s.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
		require.NoError(t, err)
	}
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.Error(t, err)
	require.Nil(t, op)
	now = now.Add(7 * 24 * time.Hour)
	require.NoError(t, s.Cleanup(t.Context()))
	_, _, err = s.GetRecord(t.Context(), r.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func TestCleanupConcurrentDeleteIsRetryable(t *testing.T) {
	db := &hookDB{Client: inmemory.NewClient()}
	now := time.Now().UTC()
	s := NewStore(db, func() time.Time { return now })
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
	require.NoError(t, err)
	now = now.Add(7 * 24 * time.Hour)
	db.beforeDelete = func() { require.NoError(t, s.Cleanup(t.Context())) }
	require.ErrorIs(t, s.Cleanup(t.Context()), &database.ErrConcurrency{})
	require.NoError(t, s.Cleanup(t.Context()))
}

func TestAPIServerBackendLifecycle(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, ucpv1alpha1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	db := apiserverstore.NewAPIServerClient(kube, "radius-system")
	now := time.Now().UTC()
	s := NewStore(db, func() time.Time { return now })
	r, recordETag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, recordETag, operation())
	require.NoError(t, err)
	c, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, routedWork(), DefaultLeaseDuration)
	require.NoError(t, err)
	result := json.RawMessage(`{"timestampNs":1700000000000000001,"d":0.1000000000000000055511151231257827,"nested":[null,{"id":18446744073709551615}]}`)
	_, err = s.CompleteOperation(t.Context(), op.Envelope(), worker, c.Attempt(), model.OperationSucceeded, result)
	require.NoError(t, err)
	for range 2 {
		read, err := s.GetOperation(t.Context(), r.ID, op.ID)
		require.NoError(t, err)
		require.Equal(t, string(result), string(read.Operation.Result), "duplicate reads must preserve JSON numbers exactly")
		require.Equal(t, model.OriginFor(r.Approval), read.Operation.Origin)
	}
	_, err = s.EndRecord(t.Context(), r.ID, recordETag, model.RecordClosed)
	require.NoError(t, err)
	now = now.Add(Retention)
	require.NoError(t, s.Cleanup(t.Context()))
	_, _, err = s.GetRecord(t.Context(), r.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	key, err := model.OperationKey(op.ID)
	require.NoError(t, err)
	_, err = db.Get(t.Context(), key)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

type pagedDB struct {
	database.Client
	queries int
}

func (d *pagedDB) Query(ctx context.Context, q database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	d.queries++
	cfg := database.NewQueryConfig(opts...)
	if cfg.MaxQueryItemCount > 0 && cfg.PaginationToken == "" {
		return &database.ObjectQueryResult{PaginationToken: "page2"}, nil
	}
	return d.Client.Query(ctx, q, opts...)
}

func TestCleanupPaginationAndLateOrphan(t *testing.T) {
	db := &hookDB{Client: inmemory.NewClient()}
	now := time.Now().UTC()
	s := NewStore(db, func() time.Time { return now })
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	key, err := model.OperationKey(op.ID)
	require.NoError(t, err)
	require.NoError(t, db.Client.Delete(t.Context(), key))
	_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
	require.NoError(t, err)
	now = now.Add(Retention)
	// Simulate an interrupted creator committing after the operation sweep.
	db.beforeDelete = func() {
		require.NoError(t, db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: op}, database.WithCreateOnly()))
	}
	pageDB := &pagedDB{Client: db}
	s = NewStore(pageDB, func() time.Time { return now })
	require.NoError(t, s.Cleanup(t.Context()))
	// Two bounded pages each for recovery records and operations, then for
	// deletion operations, deployment approvals, callback status paths, read
	// outputs and records.
	require.Equal(t, 14, pageDB.queries)
	_, err = s.GetOperation(t.Context(), r.ID, op.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{}) // An orphan is not authority.
	_, err = db.Get(t.Context(), key)
	require.NoError(t, err) // Persisted leftover must be swept next time.
	require.NoError(t, s.Cleanup(t.Context()))
	_, err = db.Get(t.Context(), key)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

// TestCleanupDeletesTiedPageBoundary checks that retention does not skip a due
// row whose PostgreSQL created_at ties the last row of a 100-item page.
func TestCleanupDeletesTiedPageBoundary(t *testing.T) {
	db := &timestampPageDB{Client: inmemory.NewClient(), timestamps: map[string]int{}}
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	s := NewStore(db, func() time.Time { return now })
	longLived := now.Add(30 * 24 * time.Hour)
	var kept []string
	keptETag := ""
	for range 100 {
		r, etag, err := s.CreateRecord(t.Context(), approval(), longLived)
		require.NoError(t, err)
		if kept == nil {
			keptETag = etag
		}
		kept = append(kept, r.ID)
	}
	var keptOps []string
	for range 100 {
		op, _, err := s.CreateOperation(t.Context(), kept[0], keptETag, operation())
		require.NoError(t, err)
		keptOps = append(keptOps, op.ID)
	}
	due, dueETag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	dueOp, _, err := s.CreateOperation(t.Context(), due.ID, dueETag, operation())
	require.NoError(t, err)
	_, err = s.EndRecord(t.Context(), due.ID, dueETag, model.RecordClosed)
	require.NoError(t, err)

	tie := func(last, prior string) {
		db.timestamps[last] = db.timestamps[prior]
	}
	dueKey, err := model.RecordKey(due.ID)
	require.NoError(t, err)
	priorKey, err := model.RecordKey(kept[99])
	require.NoError(t, err)
	tie(dueKey, priorKey)
	dueOpKey, err := model.OperationKey(dueOp.ID)
	require.NoError(t, err)
	priorOpKey, err := model.OperationKey(keptOps[99])
	require.NoError(t, err)
	tie(dueOpKey, priorOpKey)

	now = now.Add(Retention)
	require.NoError(t, s.Cleanup(t.Context()))
	_, err = db.Get(t.Context(), dueOpKey)
	require.ErrorIs(t, err, &database.ErrNotFound{}, "a due operation tied at a page boundary must be deleted")
	_, err = db.Get(t.Context(), dueKey)
	require.ErrorIs(t, err, &database.ErrNotFound{}, "a due record tied at a page boundary must be deleted")
	_, err = db.Get(t.Context(), priorKey)
	require.NoError(t, err)
	_, err = db.Get(t.Context(), priorOpKey)
	require.NoError(t, err)
}

// TestCleanupThroughPostgresQuery checks that every cleanup scan uses the
// real PostgreSQL adapter without a timestamp cursor or LIMIT.
func TestCleanupThroughPostgresQuery(t *testing.T) {
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	db := &postgresQueryDB{Client: inmemory.NewClient(), t: t}
	s := NewStore(db, func() time.Time { return now })
	env, etag := queuedOperation(t, s, approval())
	_, err := s.EndRecord(t.Context(), env.RecordID, etag, model.RecordClosed)
	require.NoError(t, err)
	db.queries = 0
	now = now.Add(Retention)
	require.NoError(t, s.Cleanup(t.Context()))
	require.Equal(t, 7, db.queries, "two recovery and five retention scans")
	_, _, err = s.GetRecord(t.Context(), env.RecordID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	key, err := model.OperationKey(env.OperationID)
	require.NoError(t, err)
	_, err = db.Client.Get(t.Context(), key)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

// baseFormatOperation rewrites a stored operation into the shape the base
// store wrote before operations carried an origin: the same document without
// the origin key.
func baseFormatOperation(t *testing.T, s *Store, operationID string) {
	t.Helper()
	key, err := model.OperationKey(operationID)
	require.NoError(t, err)
	obj, err := s.db.Get(t.Context(), key)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, obj.As(&doc))
	require.Contains(t, doc, "origin")
	delete(doc, "origin")
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: doc}, database.WithETag(obj.ETag)))
}

// TestCleanupCollectsBaseFormatOperation checks that a queued operation the
// base store wrote without an origin stays unexecutable, yet neither blocks
// the record-end cascade nor stops cleanup of it and unrelated due records.
func TestCleanupCollectsBaseFormatOperation(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoke=%v", revoke), func(t *testing.T) {
			s, now := fixture(t)
			env, etag := queuedOperation(t, s, approval())
			baseFormatOperation(t, s, env.OperationID)
			unrelated, unrelatedETag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			_, err = s.EndRecord(t.Context(), unrelated.ID, unrelatedETag, model.RecordClosed)
			require.NoError(t, err)

			denied := func(msg string) {
				t.Helper()
				_, err := s.GetOperation(t.Context(), env.RecordID, env.OperationID)
				require.ErrorIs(t, err, &database.ErrInvalid{}, msg)
				_, err = s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
				require.Error(t, err, msg)
			}
			present := func(id string) bool {
				t.Helper()
				_, err := s.db.Get(t.Context(), id)
				if errors.Is(err, &database.ErrNotFound{}) {
					return false
				}
				require.NoError(t, err)
				return true
			}
			opKey, err := model.OperationKey(env.OperationID)
			require.NoError(t, err)
			recordKey, err := model.RecordKey(env.RecordID)
			require.NoError(t, err)
			unrelatedKey, err := model.RecordKey(unrelated.ID)
			require.NoError(t, err)

			denied("before expiry")
			if revoke {
				_, err = s.EndRecord(t.Context(), env.RecordID, etag, model.RecordRevoked)
				require.NoError(t, err, "the cascade skips the unexecutable operation")
				require.NoError(t, s.CancelOpenOperations(t.Context(), env.RecordID))
				denied("after revocation")
			}

			*now = now.Add(DefaultLifetime)
			require.NoError(t, s.Cleanup(t.Context()), "expiry pass")
			denied("after the expiry pass")
			require.True(t, present(opKey))
			require.True(t, present(unrelatedKey))

			*now = now.Add(Retention)
			require.NoError(t, s.Cleanup(t.Context()), "retention pass")
			require.False(t, present(opKey))
			require.False(t, present(recordKey))
			require.False(t, present(unrelatedKey))
			require.NoError(t, s.Cleanup(t.Context()), "second retention pass")
		})
	}
}

// TestCascadeRejectsInvalidOrigin checks that only an absent origin is
// treated as base-format: a stored origin that is invalid or differs from the
// record's still fails cancellation instead of being skipped.
func TestCascadeRejectsInvalidOrigin(t *testing.T) {
	for name, origin := range map[string]any{
		"zero":     map[string]any{},
		"null":     nil,
		"mismatch": map[string]any{"kind": "recipe", "recipe": map[string]any{"reference": "other"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			env, etag := queuedOperation(t, s, approval())
			key, err := model.OperationKey(env.OperationID)
			require.NoError(t, err)
			obj, err := s.db.Get(t.Context(), key)
			require.NoError(t, err)
			var doc map[string]any
			require.NoError(t, obj.As(&doc))
			doc["origin"] = origin
			require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: doc}, database.WithETag(obj.ETag)))
			_, err = s.EndRecord(t.Context(), env.RecordID, etag, model.RecordRevoked)
			require.ErrorIs(t, err, &database.ErrInvalid{})
		})
	}
}

func TestEmptyAndStaleETags(t *testing.T) {
	s, _ := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	for _, bad := range []string{"", "stale"} {
		_, err = s.EndRecord(t.Context(), r.ID, bad, model.RecordClosed)
		require.Error(t, err)
		_, _, err = s.CreateOperation(t.Context(), r.ID, bad, operation())
		require.Error(t, err)
	}
	op, opETag, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	for _, bad := range []string{"", "stale"} {
		_, err = s.TransitionOperation(t.Context(), r.ID, op.ID, bad, model.OperationCancelled, nil)
		require.Error(t, err)
	}
	_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, routedWork(), DefaultLeaseDuration)
	require.NoError(t, err)
	_, err = s.TransitionOperation(t.Context(), r.ID, op.ID, opETag, model.OperationCancelled, nil)
	require.ErrorIs(t, err, &database.ErrConcurrency{}, "a claim changes the ETag")
}

func TestLateExpiryDoesNotExtendRetention(t *testing.T) {
	s, now := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	*now = r.ExpiresAt.Add(3 * 24 * time.Hour)
	_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
	require.NoError(t, err)
	got, _, err := s.GetRecord(t.Context(), r.ID)
	require.NoError(t, err)
	require.Equal(t, model.RecordExpired, got.Status)
	require.Equal(t, r.ExpiresAt, *got.EndedAt)
	*now = r.ExpiresAt.Add(Retention)
	require.NoError(t, s.Cleanup(t.Context()))
	_, _, err = s.GetRecord(t.Context(), r.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func TestCleanupPreservesLongLivedActiveRecord(t *testing.T) {
	s, now := fixture(t)
	r, _, err := s.CreateRecord(t.Context(), approval(), now.Add(30*24*time.Hour))
	require.NoError(t, err)
	*now = now.Add(8 * 24 * time.Hour)
	require.NoError(t, s.Cleanup(t.Context()))
	got, _, err := s.GetRecord(t.Context(), r.ID)
	require.NoError(t, err)
	require.True(t, got.Active(*now))
}

func TestCleanupFailureKeepsRecordForRetry(t *testing.T) {
	db := inmemory.NewClient()
	now := time.Now().UTC()
	s := NewStore(db, func() time.Time { return now })
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	_, _, err = s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
	require.NoError(t, err)
	now = now.Add(Retention)
	broken := NewStore(failingDB{Client: db, fail: "delete"}, func() time.Time { return now })
	require.ErrorIs(t, broken.Cleanup(t.Context()), errUnavailable)
	_, _, err = s.GetRecord(t.Context(), r.ID)
	require.NoError(t, err)
	require.NoError(t, s.Cleanup(t.Context()))
}

type failingDB struct {
	database.Client
	fail string
}

var errUnavailable = errors.New("unavailable")

func (d failingDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	if d.fail == "get" {
		return nil, errUnavailable
	}
	return d.Client.Get(ctx, id, opts...)
}

func (d failingDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if d.fail == "save" {
		return errUnavailable
	}
	return d.Client.Save(ctx, obj, opts...)
}

func (d failingDB) Query(ctx context.Context, query database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if d.fail == "query" {
		return nil, errUnavailable
	}
	return d.Client.Query(ctx, query, opts...)
}

func (d failingDB) Delete(ctx context.Context, id string, opts ...database.DeleteOptions) error {
	if d.fail == "delete" {
		return errUnavailable
	}
	return d.Client.Delete(ctx, id, opts...)
}

func TestStorageFailures(t *testing.T) {
	for _, failure := range []string{"get", "save", "query", "delete"} {
		t.Run(failure, func(t *testing.T) {
			db := inmemory.NewClient()
			now := time.Now().UTC()
			s := NewStore(db, func() time.Time { return now })
			r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
			require.NoError(t, err)
			now = now.Add(7 * 24 * time.Hour)
			s = NewStore(failingDB{Client: db, fail: failure}, func() time.Time { return now })
			if failure == "save" {
				_, _, err = s.CreateRecord(t.Context(), approval(), time.Time{})
			} else if failure == "get" {
				_, _, err = s.GetRecord(t.Context(), r.ID)
			} else {
				err = s.Cleanup(t.Context())
			}
			require.ErrorIs(t, err, errUnavailable)
		})
	}
}

type secondReadFailureDB struct {
	database.Client
	reads int
}

func (d *secondReadFailureDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	d.reads++
	if d.reads == 2 {
		return nil, errUnavailable
	}
	return d.Client.Get(ctx, id, opts...)
}

func TestCreateOperationCommittedReference(t *testing.T) {
	db := &secondReadFailureDB{Client: inmemory.NewClient()}
	s := NewStore(db, time.Now)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.Nil(t, op, "a committed reference must not report successful authorization")
	require.ErrorIs(t, err, errUnavailable)
	var committed interface {
		CommittedOperation() (string, string)
	}
	require.ErrorAs(t, err, &committed)
	var typed *OperationCommittedError
	require.ErrorAs(t, err, &typed)
	id, operationETag := committed.CommittedOperation()
	require.Equal(t, id, typed.OperationID)
	require.Equal(t, operationETag, typed.ETag)
	require.NotEmpty(t, id)
	read, err := s.GetOperation(t.Context(), r.ID, id)
	require.NoError(t, err)
	require.Equal(t, model.OperationQueued, read.Operation.Status)
	require.Equal(t, operationETag, read.ETag)
	page, err := db.Query(t.Context(), database.Query{RootScope: model.RootScope, ResourceType: model.OperationType})
	require.NoError(t, err)
	require.Len(t, page.Items, 1, "recovery must read the committed ID rather than allocate a duplicate")
}

func TestTransitionRejectsInvalidUTF8(t *testing.T) {
	s, _ := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	c, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, routedWork(), DefaultLeaseDuration)
	require.NoError(t, err)
	etag = c.ETag
	result := json.RawMessage{'"', 0xff, '"'}
	require.True(t, json.Valid(result), "the regression must pass JSON syntax validation")
	_, err = s.CompleteOperation(t.Context(), op.Envelope(), worker, c.Attempt(), model.OperationSucceeded, result)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, err = s.TransitionOperation(t.Context(), r.ID, op.ID, etag, model.OperationSucceeded, result)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	read, err := s.GetOperation(t.Context(), r.ID, op.ID)
	require.NoError(t, err)
	require.Equal(t, model.OperationRunning, read.Operation.Status)
	require.Equal(t, etag, read.ETag)
	require.Nil(t, read.Operation.Result)
}

func TestLateOperationInsertIsCancelled(t *testing.T) {
	for _, failRecovery := range []bool{false, true} {
		t.Run(fmt.Sprint(failRecovery), func(t *testing.T) {
			db := &saveHookDB{Client: inmemory.NewClient()}
			now := time.Now().UTC()
			s := NewStore(db, func() time.Time { return now })
			r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			db.beforeSave = func(*database.Object) {
				_, err := s.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
				require.NoError(t, err)
				if failRecovery {
					db.beforeSave = func(*database.Object) { db.Client = &failOperationSaveDB{Client: db.Client} }
				}
			}
			op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
			require.Nil(t, op)
			require.ErrorIs(t, err, ErrNotActive)
			var committed *OperationCommittedError
			require.ErrorAs(t, err, &committed)
			read, err := s.GetOperation(t.Context(), r.ID, committed.OperationID)
			require.NoError(t, err)
			require.Equal(t, committed.ETag, read.ETag)
			if failRecovery {
				require.ErrorIs(t, committed, errUnavailable)
				require.Equal(t, model.OperationQueued, read.Operation.Status)
			} else {
				require.Equal(t, model.OperationCancelled, read.Operation.Status)
			}
		})
	}
}

func TestCleanupMalformedOperationDoesNotBlockRecords(t *testing.T) {
	s, now := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
	require.NoError(t, err)
	key, err := model.OperationKey("00000000-0000-0000-0000-000000000001")
	require.NoError(t, err)
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: &model.Operation{
		ID: "00000000-0000-0000-0000-000000000001", RecordID: "invalid-owner", Status: model.OperationQueued,
	}}))
	*now = now.Add(Retention)
	err = s.Cleanup(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), key)
	_, _, err = s.GetRecord(t.Context(), r.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	_, err = s.db.Get(t.Context(), key)
	require.NoError(t, err, "malformed rows must be retained for repair")
}

type cancelAfterDeleteDB struct {
	database.Client
	cancel  context.CancelFunc
	deletes int
}

func (d *cancelAfterDeleteDB) Delete(ctx context.Context, id string, opts ...database.DeleteOptions) error {
	if err := d.Client.Delete(ctx, id, opts...); err != nil {
		return err
	}
	d.deletes++
	d.cancel()
	return nil
}

func TestCleanupCancellationBetweenItems(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db := &cancelAfterDeleteDB{Client: inmemory.NewClient(), cancel: cancel}
	now := time.Now()
	s := NewStore(db, func() time.Time { return now })
	for range 2 {
		r, etag, err := s.CreateRecord(ctx, approval(), time.Time{})
		require.NoError(t, err)
		_, err = s.EndRecord(ctx, r.ID, etag, model.RecordClosed)
		require.NoError(t, err)
	}
	now = now.Add(Retention)
	require.ErrorIs(t, s.Cleanup(ctx), context.Canceled)
	require.Equal(t, 1, db.deletes)
	page, err := db.Query(t.Context(), database.Query{RootScope: model.RootScope, ResourceType: model.RecordType})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
}

func TestCleanupPostgresTiedPageBoundary(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	for _, zone := range []string{"UTC", "Europe/Berlin"} {
		t.Run(zone, func(t *testing.T) {
			conn, err := pgx.Connect(t.Context(), url)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
			_, err = conn.Exec(t.Context(), `CREATE TEMP TABLE resources (
				id TEXT PRIMARY KEY, original_id TEXT NOT NULL, resource_type TEXT NOT NULL,
				root_scope TEXT NOT NULL, routing_scope TEXT NOT NULL, etag TEXT NOT NULL,
				created_at TIMESTAMP(6) WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP, resource_data JSONB NOT NULL
			)`)
			require.NoError(t, err)
			_, err = conn.Exec(t.Context(), `SELECT set_config('TimeZone', $1, false)`, zone)
			require.NoError(t, err)
			now := time.Now().UTC()
			db := postgres.NewPostgresClient(conn)
			s := NewStore(db, func() time.Time { return now })
			r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			live, _, err := s.CreateRecord(t.Context(), approval(), now.Add(30*24*time.Hour))
			require.NoError(t, err)
			var operationKeys []string
			for range 101 {
				op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
				require.NoError(t, err)
				key, err := model.OperationKey(op.ID)
				require.NoError(t, err)
				operationKeys = append(operationKeys, key)
			}
			_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
			require.NoError(t, err)
			_, err = conn.Exec(t.Context(), `UPDATE resources SET created_at = $1`, now)
			require.NoError(t, err)
			now = now.Add(Retention)
			require.NoError(t, s.Cleanup(t.Context()))
			for _, key := range operationKeys {
				_, err := db.Get(t.Context(), key)
				require.ErrorIs(t, err, &database.ErrNotFound{}, key)
			}
			_, _, err = s.GetRecord(t.Context(), r.ID)
			require.ErrorIs(t, err, &database.ErrNotFound{})
			_, _, err = s.GetRecord(t.Context(), live.ID)
			require.NoError(t, err)
		})
	}
}
