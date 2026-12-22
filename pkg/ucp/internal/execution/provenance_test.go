// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

const (
	controllerComponent = "radius-controller.radius-system.svc"
	sourceCluster       = "cluster-a"
	namespaceUID        = "11111111-1111-4111-8111-111111111111"
	sourceUID           = "22222222-2222-4222-8222-222222222222"
	ownerUID            = "33333333-3333-4333-8333-333333333333"
	ownedResource       = "/planes/radius/local/resourcegroups/dev/providers/applications.core/containers/web"
	ownedWrite          = "Applications.Core/containers/write"
	ownedDelete         = "Applications.Core/containers/delete"
)

func sourceProvenance() model.Provenance {
	return model.Provenance{
		ClusterID: sourceCluster,
		Namespace: model.NamespaceKey{Name: "team-a", UID: namespaceUID},
		Source:    model.ObjectKey{Group: "radapp.io", Kind: "Deployment", Namespace: "team-a", Name: "web", UID: sourceUID},
		Owners: []model.ObjectKey{
			{Group: "source.toolkit.fluxcd.io", Kind: "GitRepository", Namespace: "team-a", Name: "repo", UID: ownerUID},
		},
		Snapshot: &model.SourceSnapshot{Generation: 3},
		Audit:    &model.SourceAudit{GitURL: "https://example.com/repo.git", Revision: "main@sha1:abc", Path: "./app"},
	}
}

// withSource returns p bound to another source object UID.
func withSource(p model.Provenance, name, uid string) model.Provenance {
	p.Source.Name, p.Source.UID = name, uid
	p.Owners = nil
	return p
}

func sourceApproval(p model.Provenance) model.Approval {
	return model.Approval{
		Subject: "user", Submitter: controllerComponent, Application: "/app", Environment: "/env",
		Actions: []string{ownedWrite}, Targets: []string{ownedResource},
		Bounds:         []model.ActionTarget{{Action: ownedWrite, Target: ownedResource}},
		Routes:         []model.ActionTarget{{Action: ownedWrite, Target: ownedResource}},
		TemplateDigest: "sha256:approved", Provenance: &p,
	}
}

func admitAll(context.Context, model.Approval) error { return nil }

// currentGeneration advances s to policy generation 1 if it has none, as a
// controller host does before it publishes its first policy, and returns the
// current generation.
func currentGeneration(t *testing.T, s *Store) uint64 {
	t.Helper()
	current, err := s.PolicyGeneration(t.Context())
	require.NoError(t, err)
	if current == 0 {
		current, err = s.AdvancePolicyGeneration(t.Context(), 1)
		require.NoError(t, err)
	}
	return current
}

// policyGeneration returns the generation a record for a must carry: the
// current one for a policy-bound record and 0 otherwise.
func policyGeneration(t *testing.T, s *Store, a model.Approval) uint64 {
	t.Helper()
	if !model.PolicyBound(a) {
		return 0
	}
	return currentGeneration(t, s)
}

func createSource(t *testing.T, s *Store, a model.Approval) *model.Record {
	t.Helper()
	r, _, err := s.CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
	require.NoError(t, err)
	return r
}

func activeRecords(t *testing.T, s *Store) []string {
	t.Helper()
	var ids []string
	require.NoError(t, s.each(t.Context(), model.RecordType, func(obj database.Object) error {
		var r model.Record
		require.NoError(t, obj.As(&r))
		if r.Status == model.RecordActive {
			ids = append(ids, r.ID)
		}
		return nil
	}))
	return ids
}

func TestCreateRecordRejectsSourceBinding(t *testing.T) {
	s, _ := fixture(t)
	bound := sourceApproval(sourceProvenance())
	_, _, err := s.CreateRecord(t.Context(), bound, time.Time{})
	require.ErrorIs(t, err, &database.ErrInvalid{})
	deleteOnly := approval()
	deleteOnly.DeleteOnly = true
	_, _, err = s.CreateRecord(t.Context(), deleteOnly, time.Time{})
	require.ErrorIs(t, err, &database.ErrInvalid{})
	require.Empty(t, activeRecords(t, s))
}

func TestCreateSourceRecord(t *testing.T) {
	s, _ := fixture(t)
	p := sourceProvenance()
	var seen []model.Approval
	r, etag, err := s.CreateSourceRecord(t.Context(), sourceApproval(p), currentGeneration(t, s), time.Time{}, func(_ context.Context, a model.Approval) error {
		seen = append(seen, a)
		a.Provenance.Source.UID = ownerUID // a callback cannot alter what is stored
		return nil
	})
	require.NoError(t, err)
	require.Len(t, seen, 2, "admission runs before and after the write")
	got, gotETag, err := s.GetRecord(t.Context(), r.ID)
	require.NoError(t, err)
	require.Equal(t, etag, gotETag)
	require.Equal(t, &p, got.Approval.Provenance)
}

func TestCreateSourceRecordAdmissionCannotMutateApproval(t *testing.T) {
	s, _ := fixture(t)
	approval := sourceApproval(sourceProvenance())
	approval.Recipe = &model.RecipeReference{
		Reference: "registry/recipe@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	queueWaitLimit := 5 * time.Minute
	approval.QueueWaitLimit = &queueWaitLimit

	r, _, err := s.CreateSourceRecord(t.Context(), approval, policyGeneration(t, s, approval), time.Time{}, func(_ context.Context, a model.Approval) error {
		a.Recipe.Reference = "registry/mutated@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
		*a.QueueWaitLimit = time.Hour
		a.Provenance.Snapshot.Generation = 99
		a.Provenance.Audit.GitURL = "https://attacker.example/repo.git"
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "registry/recipe@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		approval.Recipe.Reference)
	require.Equal(t, 5*time.Minute, *approval.QueueWaitLimit)
	require.Equal(t, int64(3), approval.Provenance.Snapshot.Generation)
	require.Equal(t, "https://example.com/repo.git", approval.Provenance.Audit.GitURL)

	got, _, err := s.GetRecord(t.Context(), r.ID)
	require.NoError(t, err)
	require.Equal(t, approval.Recipe, got.Approval.Recipe)
	require.Equal(t, approval.QueueWaitLimit, got.Approval.QueueWaitLimit)
	require.Equal(t, approval.Provenance.Snapshot, got.Approval.Provenance.Snapshot)
	require.Equal(t, approval.Provenance.Audit, got.Approval.Provenance.Audit)
}

func TestCreateSourceRecordRejections(t *testing.T) {
	malformed := sourceProvenance()
	malformed.Namespace.UID = "NOT-A-UUID"
	upper := sourceProvenance()
	upper.Source.UID = "22222222-2222-4222-8222-22222222222A"
	parented := sourceApproval(sourceProvenance())
	parented.ParentRecordID = "44444444-4444-4444-8444-444444444444"
	deleteWrite := sourceApproval(sourceProvenance())
	deleteWrite.DeleteOnly = true
	for name, tc := range map[string]struct {
		approval model.Approval
		admit    Admission
	}{
		"no provenance":       {approval(), admitAll},
		"no admission":        {sourceApproval(sourceProvenance()), nil},
		"malformed namespace": {sourceApproval(malformed), admitAll},
		"case-folded UID":     {sourceApproval(upper), admitAll},
		"parent":              {parented, admitAll},
		"delete-only writes":  {deleteWrite, admitAll},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			_, _, err := s.CreateSourceRecord(t.Context(), tc.approval, policyGeneration(t, s, tc.approval), time.Time{}, tc.admit)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			require.Empty(t, activeRecords(t, s))
		})
	}
}

func TestCreateSourceRecordAdmission(t *testing.T) {
	denied := errors.New("namespace principal's effective permissions deny")
	t.Run("denied before write", func(t *testing.T) {
		s, _ := fixture(t)
		_, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(sourceProvenance()), currentGeneration(t, s), time.Time{},
			func(context.Context, model.Approval) error { return denied })
		require.ErrorIs(t, err, ErrNotAdmitted)
		require.ErrorIs(t, err, denied)
		require.Empty(t, activeRecords(t, s))
	})
	t.Run("narrowed during write", func(t *testing.T) {
		s, _ := fixture(t)
		calls := 0
		_, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(sourceProvenance()), currentGeneration(t, s), time.Time{},
			func(context.Context, model.Approval) error {
				if calls++; calls == 2 {
					return denied
				}
				return nil
			})
		require.ErrorIs(t, err, ErrNotAdmitted)
		require.Empty(t, activeRecords(t, s), "a record written under the old policy is revoked")
	})
}

func TestReaderValidatesStoredProvenance(t *testing.T) {
	malformed := sourceApproval(sourceProvenance())
	malformed.Provenance.Source.Namespace = "team-b"
	tooDeep := sourceApproval(sourceProvenance())
	for i := range model.MaxOwnerChain {
		tooDeep.Provenance.Owners = append(tooDeep.Provenance.Owners, model.ObjectKey{
			Kind: "ConfigMap", Namespace: "team-a", Name: "o", UID: "55555555-5555-4555-8555-55555555555" + string(rune('a'+i)),
		})
	}
	deleteWrite := sourceApproval(sourceProvenance())
	deleteWrite.DeleteOnly = true
	unbound := approval()
	unbound.DeleteOnly = true
	for name, a := range map[string]model.Approval{
		"source outside namespace": malformed,
		"owner chain too long":     tooDeep,
		"delete-only write":        deleteWrite,
		"delete-only unbound":      unbound,
	} {
		t.Run(name, func(t *testing.T) {
			s, now := fixture(t)
			r := model.Record{ID: "66666666-6666-4666-8666-666666666666", Approval: a, CreatedAt: *now,
				ExpiresAt: now.Add(time.Hour), Status: model.RecordActive}
			key, err := model.RecordKey(r.ID)
			require.NoError(t, err)
			_, err = s.save(t.Context(), key, r, database.WithCreateOnly())
			require.NoError(t, err)
			_, _, err = s.GetRecord(t.Context(), r.ID)
			require.ErrorIs(t, err, &database.ErrInvalid{})
		})
	}
}

func TestRevokeNamespace(t *testing.T) {
	s, _ := fixture(t)
	p := sourceProvenance()
	kept := createSource(t, s, sourceApproval(p))
	blockedApproval := sourceApproval(withSource(p, "api", "77777777-7777-4777-8777-777777777777"))
	blockedApproval.Application = "/blocked"
	blocked := createSource(t, s, blockedApproval)
	childOf := blocked.Approval
	childOf.ParentRecordID = blocked.ID
	blockedChild, _, err := s.CreateNestedRecord(t.Context(), blocked.ID, etagOf(t, s, blocked.ID), childOf, time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), blockedChild.ID, etagOf(t, s, blockedChild.ID), bind(t, ownedResource, ownedWrite))
	require.NoError(t, err)
	blockedOp := op.Envelope()

	recreated := withSource(p, "old", "88888888-8888-4888-8888-888888888888")
	recreated.Namespace.UID = "99999999-9999-4999-8999-999999999999"
	recreated.Source.Namespace = p.Namespace.Name
	stale := createSource(t, s, sourceApproval(recreated))

	otherNamespace := withSource(p, "web", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	otherNamespace.Namespace = model.NamespaceKey{Name: "team-b", UID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}
	otherNamespace.Source.Namespace = "team-b"
	otherNS := createSource(t, s, func() model.Approval { a := sourceApproval(otherNamespace); a.Application = "/blocked"; return a }())
	otherCluster := p
	otherCluster.ClusterID = "cluster-b"
	otherCl := createSource(t, s, func() model.Approval { a := sourceApproval(otherCluster); a.Application = "/blocked"; return a }())
	legacy := createRecord(t, s, approval())

	cleanup := deleteOnlyApproval(p)
	cleanup.Application = "/blocked"
	deleteOnly := createSource(t, s, cleanup)

	allowed := func(a model.Approval) bool { return a.Application != "/blocked" }
	ended, err := s.RevokeNamespace(t.Context(), sourceCluster, p.Namespace, allowed)
	require.NoError(t, err)
	// The child is ended either by the scan or by its parent's cascade.
	require.Subset(t, []string{blocked.ID, blockedChild.ID, stale.ID}, ended)
	require.Subset(t, ended, []string{blocked.ID, stale.ID})
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, blocked.ID))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, blockedChild.ID))
	require.Equal(t, model.OperationCancelled, stored(t, s, blockedOp).Operation.Status)
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, stale.ID))
	for _, id := range []string{kept.ID, otherNS.ID, otherCl.ID, legacy.ID, deleteOnly.ID} {
		require.Equal(t, model.RecordActive, recordStatus(t, s, id))
	}

	again, err := s.RevokeNamespace(t.Context(), sourceCluster, p.Namespace, allowed)
	require.NoError(t, err)
	require.Empty(t, again, "revocation is idempotent")

	// A recreated namespace revokes every record bound to the old UID, delete-only included.
	renewed := p.Namespace
	renewed.UID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	ended, err = s.RevokeNamespace(t.Context(), sourceCluster, renewed, func(model.Approval) bool { return true })
	require.NoError(t, err)
	require.ElementsMatch(t, []string{kept.ID, deleteOnly.ID}, ended)
}

func TestRevokeNamespaceRejectsInvalidRequests(t *testing.T) {
	s, _ := fixture(t)
	ns := sourceProvenance().Namespace
	_, err := s.RevokeNamespace(t.Context(), sourceCluster, ns, nil)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, err = s.RevokeNamespace(t.Context(), "", ns, func(model.Approval) bool { return true })
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, err = s.RevokeNamespace(t.Context(), sourceCluster, model.NamespaceKey{Name: "Team-A", UID: namespaceUID}, func(model.Approval) bool { return true })
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, err = s.RevokeObject(t.Context(), sourceCluster, ns, "not-a-uid")
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestRevokeObject(t *testing.T) {
	s, _ := fixture(t)
	p := sourceProvenance()
	bySource := createSource(t, s, sourceApproval(p))
	ownedBy := withSource(p, "api", "77777777-7777-4777-8777-777777777777")
	ownedBy.Owners = p.Owners
	byOwner := createSource(t, s, sourceApproval(ownedBy))
	unrelated := createSource(t, s, sourceApproval(withSource(p, "db", "dddddddd-dddd-4ddd-8ddd-dddddddddddd")))

	ended, err := s.RevokeObject(t.Context(), sourceCluster, p.Namespace, sourceUID)
	require.NoError(t, err)
	require.Equal(t, []string{bySource.ID}, ended)

	ended, err = s.RevokeObject(t.Context(), sourceCluster, p.Namespace, ownerUID)
	require.NoError(t, err)
	require.Equal(t, []string{byOwner.ID}, ended)
	require.Equal(t, model.RecordActive, recordStatus(t, s, unrelated.ID))

	// Object cleanup matches only the exact namespace identity.
	ended, err = s.RevokeObject(t.Context(), sourceCluster, model.NamespaceKey{Name: "team-a", UID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc"}, "dddddddd-dddd-4ddd-8ddd-dddddddddddd")
	require.NoError(t, err)
	require.Empty(t, ended)
}

func TestRevokeNamespaceContinuesPastMalformedRecords(t *testing.T) {
	s, now := fixture(t)
	p := sourceProvenance()
	a := sourceApproval(p)
	a.Application = "/blocked"
	good := createSource(t, s, a)
	bad := model.Record{ID: "66666666-6666-4666-8666-666666666666", Approval: a, CreatedAt: *now, ExpiresAt: now.Add(time.Hour), Status: model.RecordActive}
	bad.Approval.Provenance = &model.Provenance{ClusterID: sourceCluster, Namespace: p.Namespace}
	key, err := model.RecordKey(bad.ID)
	require.NoError(t, err)
	_, err = s.save(t.Context(), key, bad, database.WithCreateOnly())
	require.NoError(t, err)

	ended, err := s.RevokeNamespace(t.Context(), sourceCluster, p.Namespace, func(a model.Approval) bool { return a.Application != "/blocked" })
	require.Error(t, err, "a malformed matching record is reported")
	require.Equal(t, []string{good.ID}, ended)
}

// TestRevokeNamespaceRaceWithIssuance publishes a narrowed policy and then
// revokes while issuers race to create records under the old policy. Every
// record that survives must have been admitted by the narrowed policy.
func TestRevokeNamespaceRaceWithIssuance(t *testing.T) {
	for range 20 {
		s, _ := fixture(t)
		p := sourceProvenance()
		var narrowed atomic.Bool
		admit := func(context.Context, model.Approval) error {
			if narrowed.Load() {
				return errors.New("narrowed")
			}
			return nil
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 8 {
			wg.Go(func() {
				<-start
				prov := withSource(p, "web", "eeeeeeee-eeee-4eee-8eee-eeeeeeeeee0"+string(rune('0'+i)))
				_, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(prov), currentGeneration(t, s), time.Time{}, admit)
				if err != nil && !errors.Is(err, ErrNotAdmitted) {
					t.Errorf("unexpected issuance error: %v", err)
				}
			})
		}
		close(start)
		narrowed.Store(true)
		_, err := s.RevokeNamespace(t.Context(), sourceCluster, p.Namespace, func(model.Approval) bool { return false })
		require.NoError(t, err)
		wg.Wait()
		require.Empty(t, activeRecords(t, s), "no record admitted by the old policy survives")
	}
}

// TestRevokeNamespaceBetweenWriteAndRecheck revokes after a record is written
// but before its second admission check, the window fencing would close.
func TestRevokeNamespaceBetweenWriteAndRecheck(t *testing.T) {
	db := &hookDB{Client: inmemory.NewClient()}
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	s := NewStore(db, func() time.Time { return now })
	p := sourceProvenance()
	generation := currentGeneration(t, s)
	var narrowed atomic.Bool
	var ended []string
	db.afterSave = func() {
		narrowed.Store(true)
		var err error
		ended, err = s.RevokeNamespace(t.Context(), sourceCluster, p.Namespace, func(model.Approval) bool { return false })
		require.NoError(t, err)
	}
	_, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(p), generation, time.Time{}, func(context.Context, model.Approval) error {
		if narrowed.Load() {
			return errors.New("narrowed")
		}
		return nil
	})
	require.ErrorIs(t, err, ErrNotAdmitted)
	require.Len(t, ended, 1, "the scan saw the written record")
	require.Empty(t, activeRecords(t, s))
}

// revocationFailureDB fails saves of the named operations and record.
type revocationFailureDB struct {
	database.Client
	operations []string
	record     string
}

func (d *revocationFailureDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if op, ok := obj.Data.(*model.StoredOperation); ok && slices.Contains(d.operations, op.ID) {
		return errUnavailable
	}
	if r, ok := obj.Data.(*model.Record); ok && d.record != "" && r.ID == d.record {
		return errUnavailable
	}
	return d.Client.Save(ctx, obj, opts...)
}

func TestRevokeResumesInterruptedCascade(t *testing.T) {
	revocations := map[string]func(*Store) ([]string, error){
		"object": func(s *Store) ([]string, error) {
			return s.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, sourceUID)
		},
		"namespace": func(s *Store) ([]string, error) {
			return s.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace, func(model.Approval) bool { return false })
		},
	}
	for name, revoke := range revocations {
		t.Run(name, func(t *testing.T) {
			s, now := fixture(t)
			w := claimWrite(t, s, sourceApproval(sourceProvenance()), ownedWrite, ownedResource)
			op, _, err := s.CreateOperation(t.Context(), w.record.ID, etagOf(t, s, w.record.ID), bind(t, ownedResource, ownedWrite))
			require.NoError(t, err)
			queued := op.Envelope()
			db := s.db
			failing := []string{w.envelope.OperationID, queued.OperationID}
			s.db = &revocationFailureDB{Client: db, operations: failing}

			ended, err := revoke(s)
			require.ErrorIs(t, err, errUnavailable)
			require.Equal(t, []string{w.record.ID}, ended)
			require.Equal(t, model.RecordRevoked, recordStatus(t, s, w.record.ID))
			require.Equal(t, model.OperationRunning, stored(t, s, w.envelope).Operation.Status)
			require.Equal(t, model.OperationQueued, stored(t, s, queued).Operation.Status)

			// Only persisted state survives a restart.
			restarted := NewStore(&revocationFailureDB{Client: db, operations: failing}, func() time.Time { return *now })
			ended, err = revoke(restarted)
			require.ErrorIs(t, err, errUnavailable, "a retry reaches the terminal record's cascade")
			require.Empty(t, ended)

			restarted.db = db
			for range 2 {
				ended, err = revoke(restarted)
				require.NoError(t, err)
				require.Empty(t, ended, "an already ended record is not newly revoked")
				require.Equal(t, model.RecordRevoked, recordStatus(t, restarted, w.record.ID))
				require.Equal(t, model.OperationCancelled, stored(t, restarted, w.envelope).Operation.Status)
				require.Equal(t, model.OperationCancelled, stored(t, restarted, queued).Operation.Status)
			}
		})
	}
}

func TestRevokeObjectRetriesFailedRecordWrite(t *testing.T) {
	s, now := fixture(t)
	w := claimWrite(t, s, sourceApproval(sourceProvenance()), ownedWrite, ownedResource)
	db := s.db
	s.db = &revocationFailureDB{Client: db, record: w.record.ID}
	ended, err := s.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, sourceUID)
	require.ErrorIs(t, err, errUnavailable)
	require.Empty(t, ended)
	require.Equal(t, model.RecordActive, recordStatus(t, s, w.record.ID))
	require.Equal(t, model.OperationRunning, stored(t, s, w.envelope).Operation.Status)

	restarted := NewStore(db, func() time.Time { return *now })
	ended, err = restarted.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, sourceUID)
	require.NoError(t, err)
	require.Equal(t, []string{w.record.ID}, ended)
	require.Equal(t, model.RecordRevoked, recordStatus(t, restarted, w.record.ID))
	require.Equal(t, model.OperationCancelled, stored(t, restarted, w.envelope).Operation.Status)
}

// TestRevokeResumesOnlyMatchingCascades checks that resuming terminal cascades
// keeps the source binding: interrupted records for another source, another
// namespace identity or without provenance are left to Cleanup.
func TestRevokeResumesOnlyMatchingCascades(t *testing.T) {
	s, _ := fixture(t)
	p := sourceProvenance()
	otherSource := withSource(p, "api", "77777777-7777-4777-8777-777777777777")
	otherNamespace := p
	otherNamespace.Namespace = model.NamespaceKey{Name: "team-b", UID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc"}
	otherNamespace.Source.Namespace = "team-b"
	otherNamespace.Owners = nil
	r1, etag1, err := s.CreateSourceRecord(t.Context(), sourceApproval(otherSource), currentGeneration(t, s), time.Time{}, admitAll)
	require.NoError(t, err)
	r2, etag2, err := s.CreateSourceRecord(t.Context(), sourceApproval(otherNamespace), currentGeneration(t, s), time.Time{}, admitAll)
	require.NoError(t, err)
	unrelated := []sourceWrite{
		claimOn(t, s, r1, etag1, ownedWrite, ownedResource),
		claimOn(t, s, r2, etag2, ownedWrite, ownedResource),
		claimUnbound(t, s, ownedResource),
	}
	for _, w := range unrelated {
		endDirectly(t, s, w.record.ID, model.RecordRevoked)
	}

	ended, err := s.RevokeObject(t.Context(), sourceCluster, p.Namespace, sourceUID)
	require.NoError(t, err)
	require.Empty(t, ended)
	ended, err = s.RevokeNamespace(t.Context(), sourceCluster, p.Namespace, func(a model.Approval) bool { return a.Provenance.Source.UID != sourceUID })
	require.NoError(t, err)
	require.Empty(t, ended)
	for _, w := range unrelated {
		require.Equal(t, model.OperationRunning, stored(t, s, w.envelope).Operation.Status)
	}

	// A matching terminal record is resumed.
	ended, err = s.RevokeObject(t.Context(), sourceCluster, p.Namespace, otherSource.Source.UID)
	require.NoError(t, err)
	require.Empty(t, ended)
	require.Equal(t, model.OperationCancelled, stored(t, s, unrelated[0].envelope).Operation.Status)
	require.Equal(t, model.OperationRunning, stored(t, s, unrelated[1].envelope).Operation.Status)
}

func TestFindActiveRecord(t *testing.T) {
	s, now := fixture(t)
	a := sourceApproval(sourceProvenance())
	_, _, err := s.FindActiveRecord(t.Context(), a)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	first, _, err := s.CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), now.Add(time.Hour), admitAll)
	require.NoError(t, err)
	later, _, err := s.CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), now.Add(2*time.Hour), admitAll)
	require.NoError(t, err)
	got, _, err := s.FindActiveRecord(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, later.ID, got.ID, "the record that expires last is returned")
	endDirectly(t, s, later.ID, model.RecordRevoked)
	got, _, err = s.FindActiveRecord(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, first.ID, got.ID)
	different := a
	different.Application = "/other"
	_, _, err = s.FindActiveRecord(t.Context(), different)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	require.True(t, slices.Contains(activeRecords(t, s), first.ID))
}

func TestSourceScansIncludeTiedPageBoundary(t *testing.T) {
	for _, mode := range []string{"namespace", "object", "find"} {
		t.Run(mode, func(t *testing.T) {
			db := &timestampPageDB{Client: inmemory.NewClient(), timestamps: map[string]int{}}
			now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
			s := NewStore(db, func() time.Time { return now })
			var records []*model.Record
			for i := range 101 {
				a := sourceApproval(sourceProvenance())
				if mode == "find" {
					a.TemplateDigest = fmt.Sprintf("sha256:%d", i)
				}
				records = append(records, createSource(t, s, a))
			}
			for _, r := range records[99:] {
				key, err := model.RecordKey(r.ID)
				require.NoError(t, err)
				db.timestamps[key] = 99
			}
			if mode == "find" {
				for _, r := range records[99:] {
					found, _, err := s.FindActiveRecord(t.Context(), r.Approval)
					require.NoError(t, err)
					require.Equal(t, r.ID, found.ID)
				}
				return
			}
			var ended []string
			var err error
			if mode == "namespace" {
				ended, err = s.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace, func(model.Approval) bool { return false })
			} else {
				ended, err = s.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, sourceUID)
			}
			require.NoError(t, err)
			require.Len(t, ended, len(records))
			for _, r := range records {
				require.Equal(t, model.RecordRevoked, recordStatus(t, s, r.ID))
			}
		})
	}
}

func TestListOwnedOutputsIncludesTiedPageBoundary(t *testing.T) {
	db := &timestampPageDB{Client: inmemory.NewClient(), timestamps: map[string]int{}}
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	epoch, err := model.ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	s := NewStore(db, func() time.Time { return now })
	r := createSource(t, s, sourceApproval(sourceProvenance()))
	var keys []string
	for i := range 101 {
		id := fmt.Sprintf("%s%d", ownedResource, i)
		out := &model.OwnedOutput{
			ID: model.OwnedOutputID(id), ResourceID: id, Origin: sourceProvenance().Ref(),
			Subject: r.Approval.Subject, Application: r.Approval.Application, Environment: r.Approval.Environment,
			Evidence: model.CreationEvidence{RecordID: r.ID, OperationID: r.ID, AttemptID: r.ID,
				Generation: 1, Component: worker, PreparationID: r.ID, CreatedAt: now},
			FenceEpoch: epoch,
		}
		require.NoError(t, out.Validate())
		key, err := model.OwnedOutputKey(id)
		require.NoError(t, err)
		_, err = s.save(t.Context(), key, model.InventoryEntry{ID: out.ID, ResourceID: id, Owned: out}, database.WithCreateOnly())
		require.NoError(t, err)
		keys = append(keys, key)
	}
	db.timestamps[keys[100]] = db.timestamps[keys[99]]
	outputs, err := s.ListOwnedOutputs(t.Context(), sourceProvenance().Ref())
	require.NoError(t, err)
	require.Len(t, outputs, 101)
}

func createRecord(t *testing.T, s *Store, a model.Approval) *model.Record {
	t.Helper()
	r, _, err := s.CreateRecord(t.Context(), a, time.Time{})
	require.NoError(t, err)
	return r
}

func deleteOnlyApproval(p model.Provenance) model.Approval {
	a := sourceApproval(p)
	a.Actions = []string{ownedDelete}
	a.Bounds = []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}}
	a.Routes = a.Bounds
	a.TemplateDigest = DeleteOnlyDigest([]string{ownedResource})
	a.DeleteOnly = true
	return a
}
