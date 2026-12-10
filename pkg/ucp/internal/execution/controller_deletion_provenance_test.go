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
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"
)

var errOwnerUnreadable = errors.New("UCP cannot read the source's owner")

// storedObjects returns the stored objects of one type.
func storedObjects(t *testing.T, s *Store, resourceType string) []database.Object {
	t.Helper()
	var objs []database.Object
	require.NoError(t, s.each(t.Context(), resourceType, func(obj database.Object) error {
		objs = append(objs, obj)
		return nil
	}))
	return objs
}

// dropStored removes every stored object of the given types, as B's retention does.
func dropStored(t *testing.T, s *Store, resourceTypes ...string) []database.Object {
	t.Helper()
	var objs []database.Object
	for _, resourceType := range resourceTypes {
		for _, obj := range storedObjects(t, s, resourceType) {
			require.NoError(t, s.db.Delete(t.Context(), obj.ID))
			objs = append(objs, obj)
		}
	}
	return objs
}

// c8Load returns ref's stored deletion state; Phase is empty without a marker.
func c8Load(t *testing.T, d *ControllerSourceDeletions, ref model.SourceRef) SourceDeletionState {
	t.Helper()
	st, found, err := d.LoadSourceDeletion(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, found, st.Phase != "")
	return st
}

func restoreStored(t *testing.T, s *Store, objs []database.Object) {
	t.Helper()
	for _, obj := range objs {
		require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: obj.ID}, Data: obj.Data}))
	}
}

// c8ReachCleanup begins the terminating source's deletion and runs it to
// Cleanup, with the live owner chain readable.
func c8ReachCleanup(t *testing.T, a *ControllerAuthority, source *c4SourceFixture, ctx context.Context) SourceDeletionState {
	t.Helper()
	released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, a.deletions)
	require.NoError(t, err)
	require.False(t, released)
	st := c8Load(t, a.deletions, source.prov.Ref())
	require.Equal(t, SourceDeletionCleanup, st.Phase)
	return st
}

// An unreadable owner or a vanished template derives delete-only records from
// the provenance UCP stored at issuance, whose callbacks pass with the owner
// unreadable.
func TestC8StoredProvenanceDerivesDeletion(t *testing.T) {
	for _, vanished := range []bool{false, true} {
		t.Run(map[bool]string{false: "unreadable owner", true: "vanished template"}[vanished], func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			c4Owned(t, f, source)
			source.vanished = vanished
			source.fail(errOwnerUnreadable)

			_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
			requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			require.ErrorIs(t, err, errOwnerUnreadable, "before cleanup, stored provenance grants nothing")
			if vanished {
				err = a.ConfirmVanishedSource(ctx, c4DeleteRequest(), source.prov.Source, a.deletions)
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
				st := c8Load(t, a.deletions, source.prov.Ref())
				require.Equal(t, SourceDeletionCleanup, st.Phase)
				require.Len(t, st.Outputs, 1)
			} else {
				c8ReachCleanup(t, a, source, ctx)
			}

			record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
			require.NoError(t, err)
			p := record.Approval.Provenance
			require.True(t, record.Approval.DeleteOnly)
			require.Nil(t, p.Snapshot)
			require.Nil(t, p.Audit)
			require.Equal(t, source.prov.Ref(), p.Ref())
			require.Equal(t, source.prov.Owners, p.Owners, "owner bindings come from issuance, not a live read")
			require.Equal(t, []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}}, record.Approval.Bounds)
			again, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
			require.NoError(t, err)
			require.Equal(t, record.ID, again.ID)
			f.bounds = deleteOnlyBounds(f)
			require.NoError(t, a.CheckSourceDeletionCallback(ctx, source.prov.Source, rootAnchor(t, f.store, record.ID), c4DeleteRequest()))

			if vanished {
				// A template that is neither terminating nor gone derives nothing.
				source.vanished, source.terminating = false, false
				_, err = c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
				requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
			}
		})
	}
}

func TestC8StoredProvenanceVerifierFailsClosed(t *testing.T) {
	cases := map[string]func(*c4SourceFixture, *model.Provenance){
		"live snapshot": func(_ *c4SourceFixture, p *model.Provenance) { p.Snapshot = &model.SourceSnapshot{Generation: 1} },
		"audit": func(_ *c4SourceFixture, p *model.Provenance) {
			p.Audit = &model.SourceAudit{GitURL: "https://example.com"}
		},
		"no owners": func(_ *c4SourceFixture, p *model.Provenance) { p.Owners = nil },
		"another owner UID": func(_ *c4SourceFixture, p *model.Provenance) {
			p.Owners[0].UID = "45454545-4545-4454-8454-454545454545"
		},
		"another namespace UID": func(_ *c4SourceFixture, p *model.Provenance) { p.Namespace.UID = ownerUID },
		"another cluster":       func(_ *c4SourceFixture, p *model.Provenance) { p.ClusterID = "other-cluster" },
		"malformed source":      func(_ *c4SourceFixture, p *model.Provenance) { p.Source.UID = "" },
		"source not deleting":   func(s *c4SourceFixture, _ *model.Provenance) { s.terminating = false },
		"trusted read unavailable": func(s *c4SourceFixture, _ *model.Provenance) {
			s.deletingErr = errUnavailable
		},
		"trusted read of another incarnation": func(s *c4SourceFixture, _ *model.Provenance) {
			ref := s.prov.Ref()
			ref.Namespace.UID = ownerUID
			s.deletingRef = &ref
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			c4Owned(t, f, source)
			c8ReachCleanup(t, a, source, ctx)
			source.fail(errOwnerUnreadable)
			v := deletionVerifier{sources: source, deletions: a.deletions, component: adapterControllerComponent}
			stored, err := a.deletions.StoredSourceProvenance(ctx, source.prov.Ref(), adapterControllerComponent)
			require.NoError(t, err)
			require.NoError(t, v.VerifySource(ctx, stored), "the fixture must reach the stored fallback")
			stored.Owners = append([]model.ObjectKey(nil), stored.Owners...)
			change(source, &stored)
			require.ErrorIs(t, v.VerifySource(ctx, stored), errOwnerUnreadable, "a refused fallback returns the live verifier's error")
		})
	}

	for name, cleanup := range map[string]bool{"deletion still revoking": false, "stored provenance retained away": true} {
		t.Run(name, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			c4Owned(t, f, source)
			stored, err := a.deletions.StoredSourceProvenance(ctx, source.prov.Ref(), adapterControllerComponent)
			require.NoError(t, err)
			if cleanup {
				c8ReachCleanup(t, a, source, ctx)
				dropStored(t, f.store, model.OperationType, model.RecordType)
			} else {
				_, err = a.deletions.BeginSourceDeletion(ctx, source.prov)
				require.NoError(t, err)
			}
			source.fail(errOwnerUnreadable)
			v := deletionVerifier{sources: source, deletions: a.deletions, component: adapterControllerComponent}
			require.ErrorIs(t, v.VerifySource(ctx, stored), errOwnerUnreadable)
		})
	}
	t.Run("undecodable marker", func(t *testing.T) {
		f, a, source, ctx := c4Authority(t)
		c4Owned(t, f, source)
		c8ReachCleanup(t, a, source, ctx)
		c8EditMarker(t, f.store, source.prov.Ref(), func(*sourceDeletionMarker) any { return "marker" })
		err := deletionVerifier{sources: source, deletions: a.deletions, component: adapterControllerComponent}.verifyStored(ctx, source.prov)
		require.ErrorContains(t, err, "decode")
	})
	t.Run("invalid provenance", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		err := deletionVerifier{deletions: d, component: controllerComponent}.verifyStored(t.Context(), model.Provenance{})
		require.Error(t, err)
		require.NotErrorIs(t, err, errSourceDeletionPending)
	})
	t.Run("readable owners use the live verifier", func(t *testing.T) {
		_, a, source, ctx := c4Authority(t)
		v := deletionVerifier{sources: source, deletions: a.deletions, component: adapterControllerComponent}
		require.NoError(t, v.VerifySource(ctx, source.prov))
		require.Equal(t, int32(1), source.calls.Load())
	})
}

func TestC8StoredSourceFailsClosed(t *testing.T) {
	const otherName = "other"
	ref := sourceA.Ref()
	cases := map[string]func(t *testing.T, s *Store){
		"record not issued to the controller": func(t *testing.T, s *Store) {
			a := sourceApproval(sourceA)
			a.Submitter = "bicep-de.radius-system.svc"
			createSource(t, s, a)
		},
		"another namespace incarnation": func(t *testing.T, s *Store) {
			p := sourceProvenance()
			p.Namespace.UID = ownerUID
			createSource(t, s, sourceApproval(p))
		},
		"another source key": func(t *testing.T, s *Store) {
			p := sourceProvenance()
			p.Source.Name = otherName
			createSource(t, s, sourceApproval(p))
		},
		"owner binding under another key": func(t *testing.T, s *Store) {
			p := sourceB
			owner := sourceA.Source
			owner.Name = otherName
			p.Owners = []model.ObjectKey{owner}
			createSource(t, s, sourceApproval(p))
		},
		"inventory under another reference": func(t *testing.T, s *Store) {
			p := sourceProvenance()
			p.Source.Name = otherName
			recordOutput(t, s, sourceApproval(p), ownedResource)
			dropStored(t, s, model.OperationType, model.RecordType)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			s, d, _ := c8Deletions(t)
			createSource(t, s, sourceApproval(sourceA))
			setup(t, s)
			_, _, err := d.storedSource(t.Context(), ref, controllerComponent)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			_, err = d.StoredSourceProvenance(t.Context(), ref, controllerComponent)
			require.ErrorIs(t, err, &database.ErrInvalid{})
		})
	}

	t.Run("invalid reference", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		_, _, err := d.storedSource(t.Context(), model.SourceRef{}, controllerComponent)
		require.Error(t, err)
	})
	// Every failed read of the records or the marker, and a failed save of
	// the selection, surfaces; nothing is returned until all succeed.
	t.Run("unreadable records", func(t *testing.T) {
		s, d, _, db := c8FaultFixture(t, c8FaultDB{err: errUnavailable})
		createSource(t, s, sourceApproval(sourceA))
		c8Cleanup(t, d, ref)
		for k := 1; ; k++ {
			db.fail(k)
			_, err := d.StoredSourceProvenance(t.Context(), ref, controllerComponent)
			if db.calls < k {
				require.NoError(t, err)
				break
			}
			require.ErrorIs(t, err, errUnavailable, "call %d", k)
		}
		db.fail(0)
		m, _, err := d.load(t.Context(), ref)
		require.NoError(t, err)
		require.NotNil(t, m.Provenance)
	})
	t.Run("owner records alone are no provenance", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		p := sourceB
		p.Owners = []model.ObjectKey{sourceA.Source}
		createSource(t, s, sourceApproval(p))
		own, found, err := d.storedSource(t.Context(), ref, controllerComponent)
		require.NoError(t, err)
		require.Nil(t, own)
		require.True(t, found, "a descendant record names the source")
		_, err = d.StoredSourceProvenance(t.Context(), ref, controllerComponent)
		require.ErrorIs(t, err, errNoStoredProvenance)
	})
	t.Run("earliest delete-only record without an issuance", func(t *testing.T) {
		s, d, now := c8Deletions(t)
		first := createSource(t, s, deleteOnlyApproval(sourceA))
		*now = now.Add(time.Minute)
		createSource(t, s, deleteOnlyApproval(sourceA))
		own, _, err := d.storedSource(t.Context(), ref, controllerComponent)
		require.NoError(t, err)
		require.Equal(t, first.ID, own.ID)
	})
	t.Run("latest issuance wins over delete-only records", func(t *testing.T) {
		s, d, now := c8Deletions(t)
		createSource(t, s, sourceApproval(sourceA))
		*now = now.Add(time.Minute)
		later := sourceProvenance()
		later.Owners = append(later.Owners, model.ObjectKey{Group: "source.toolkit.fluxcd.io", Kind: "Kustomization",
			Namespace: "team-a", Name: "apps", UID: "56565656-5656-4565-8565-565656565656"})
		createSource(t, s, sourceApproval(later))
		*now = now.Add(time.Minute)
		createSource(t, s, deleteOnlyApproval(sourceA))
		prov, err := d.StoredSourceProvenance(t.Context(), ref, controllerComponent)
		require.NoError(t, err)
		require.Equal(t, later.Owners, prov.Owners)
		require.Nil(t, prov.Snapshot)
		require.Nil(t, prov.Audit)
	})
	// Cleanup persists its selection in the marker, so retention of the
	// selected record cannot switch owner chains mid-cleanup.
	t.Run("cleanup keeps its selection through partial retention", func(t *testing.T) {
		s, d, now := c8Deletions(t)
		createSource(t, s, sourceApproval(sourceA))
		*now = now.Add(time.Minute)
		later := sourceProvenance()
		later.Owners = append(later.Owners, model.ObjectKey{Group: "source.toolkit.fluxcd.io", Kind: "Kustomization",
			Namespace: "team-a", Name: "apps", UID: "56565656-5656-4565-8565-565656565656"})
		newer := createSource(t, s, sourceApproval(later))
		c8Cleanup(t, d, ref)
		prov, err := d.StoredSourceProvenance(t.Context(), ref, controllerComponent)
		require.NoError(t, err)
		require.Equal(t, later.Owners, prov.Owners)
		key, err := model.RecordKey(newer.ID)
		require.NoError(t, err)
		require.NoError(t, s.db.Delete(t.Context(), key))
		again, err := d.StoredSourceProvenance(t.Context(), ref, controllerComponent)
		require.NoError(t, err)
		require.Equal(t, prov, again)

		// The persisted selection is still re-validated on every read.
		for name, edit := range map[string]func(*model.Provenance){
			"invalid":        func(p *model.Provenance) { p.Source.UID = "" },
			"another source": func(p *model.Provenance) { p.Source.Name = otherName },
		} {
			c8EditMarker(t, s, ref, func(m *sourceDeletionMarker) any { edit(m.Provenance); return m })
			_, err = d.StoredSourceProvenance(t.Context(), ref, controllerComponent)
			require.Error(t, err, name)
			c8EditMarker(t, s, ref, func(m *sourceDeletionMarker) any { m.Provenance = &prov; return m })
		}
	})
}

func TestC8DeletionProvenanceWithoutStoredRecord(t *testing.T) {
	setup := func(t *testing.T) (*ControllerAuthority, *c4SourceFixture, context.Context) {
		f, a, source, ctx := c4Authority(t)
		c4Owned(t, f, source)
		dropStored(t, f.store, model.OperationType, model.RecordType)
		return a, source, ctx
	}
	t.Run("terminating source uses the live owner chain", func(t *testing.T) {
		a, source, ctx := setup(t)
		record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		require.NoError(t, err)
		require.Equal(t, source.prov.Snapshot, record.Approval.Provenance.Snapshot, "a live capture, verified live")

		source.fail(errOwnerUnreadable)
		_, err = c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		require.Error(t, err)
	})
	t.Run("unreadable marker fails closed", func(t *testing.T) {
		a, source, ctx := setup(t)
		c8ReachCleanup(t, a, source, ctx)
		c8EditMarker(t, a.deletions.store, source.prov.Ref(), func(*sourceDeletionMarker) any { return "malformed" })
		_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	})
	t.Run("marker read failing after the chain read fails closed", func(t *testing.T) {
		a, source, ctx := setup(t)
		c8ReachCleanup(t, a, source, ctx)
		ref := source.prov.Ref()
		key := sourceDeletionKey(sourceDeletionID(ref.ClusterID, ref.Namespace, ref.Source.UID))
		a.deletions.store.db = &markerReadFailsDB{Client: a.deletions.store.db, key: key, after: 1}
		_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	})
	t.Run("vanished source has nothing to derive from", func(t *testing.T) {
		a, source, ctx := setup(t)
		source.vanished = true
		_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	})
}

// Deletion pins the owner chain UCP verified when it began. A live chain that
// later verifies differently, or one that verifies only after deletion began
// unverified, derives no delete authority and issues no fresh delete.
func TestC8DeletionPinsVerifiedOwners(t *testing.T) {
	t.Run("live chain changes after cleanup begins", func(t *testing.T) {
		f, a, source, ctx := c4Authority(t)
		c4Owned(t, f, source)
		st := c8ReachCleanup(t, a, source, ctx)
		require.Equal(t, source.prov.Owners, st.Owners)
		pinned := slices.Clone(source.prov.Owners)
		source.prov.Owners[0].Name = "another-owner"

		_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
		require.ErrorIs(t, err, model.ErrSourceChanged)
		exec := &c8Executor{t: t, store: f.store}
		a.deletions.outputs = exec
		released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, a.deletions)
		require.False(t, released)
		requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
		require.Zero(t, exec.calls)
		require.Equal(t, pinned, c8Load(t, a.deletions, source.prov.Ref()).Owners)
	})
	t.Run("unverified chain begins recovery-only", func(t *testing.T) {
		f, a, source, ctx := c4Authority(t)
		c4Owned(t, f, source)
		dropStored(t, f.store, model.OperationType, model.RecordType)
		source.fail(errOwnerUnreadable)
		exec := &c8Executor{t: t, store: f.store}
		a.deletions.outputs = exec
		st := c8ReachCleanup(t, a, source, ctx)
		released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, a.deletions)
		require.False(t, released)
		requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
		require.Empty(t, st.Owners, "an unverified chain pins no owners")
		require.Zero(t, exec.calls)

		source.fail(nil)
		_, err = c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
		_, err = a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, a.deletions)
		requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
		require.Zero(t, exec.calls, "a chain verified after deletion began cannot issue")
	})
}

func TestC8VanishedSourceWithoutOutputsReleases(t *testing.T) {
	f, a, source, ctx := c4Authority(t)
	approval := sourceApproval(source.prov)
	subject, err := encodeSubject(namespaceIdentity(source.prov.Namespace.Name).Principal)
	require.NoError(t, err)
	approval.Subject, approval.Application, approval.Environment = subject, f.bounds.Application, f.bounds.Environment
	approval.Submitter = adapterControllerComponent
	createSource(t, f.store, approval)
	source.vanished = true

	require.NoError(t, a.ConfirmVanishedSource(ctx, c4DeleteRequest(), source.prov.Source, a.deletions),
		"an active record without outputs is revoked and verified empty in one request")
	st := c8Load(t, a.deletions, source.prov.Ref())
	require.Equal(t, SourceDeletionFinalizerReady, st.Phase)
	require.Empty(t, activeRecords(t, f.store))
	require.NoError(t, a.ConfirmVanishedSource(ctx, c4DeleteRequest(), source.prov.Source, a.deletions), "release is repeatable")
}

// c8Confirmer injects faults into the durable lifecycle behind
// ConfirmVanishedSource.
type c8Confirmer struct {
	*ControllerSourceDeletions
	loadErr, confirmErr, storedErr error
	notStored, stuck               bool
}

func (c *c8Confirmer) LoadSourceDeletion(ctx context.Context, ref model.SourceRef) (SourceDeletionState, bool, error) {
	if c.loadErr != nil {
		return SourceDeletionState{}, false, c.loadErr
	}
	return c.ControllerSourceDeletions.LoadSourceDeletion(ctx, ref)
}

func (c *c8Confirmer) ConfirmVanishedSource(ctx context.Context, ref model.SourceRef) error {
	if c.confirmErr != nil {
		return c.confirmErr
	}
	return c.ControllerSourceDeletions.ConfirmVanishedSource(ctx, ref)
}

func (c *c8Confirmer) storedSource(ctx context.Context, ref model.SourceRef, component string) (*model.Record, bool, error) {
	if c.storedErr != nil || c.notStored {
		return nil, false, c.storedErr
	}
	return c.ControllerSourceDeletions.storedSource(ctx, ref, component)
}

func (c *c8Confirmer) AdvanceSourceCleanup(ctx context.Context, st SourceDeletionState) error {
	if c.stuck {
		return nil
	}
	return c.ControllerSourceDeletions.AdvanceSourceCleanup(ctx, st)
}

// Every failure confirming a vanished source with recorded outputs keeps its
// finalizer.
func TestC8ConfirmVanishedSourceFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		confirmer func(*ControllerSourceDeletions) vanishedSourceConfirmer
		reader    bool
		want      error
		phase     SourceDeletionPhase
	}{
		"no lifecycle":       {confirmer: func(*ControllerSourceDeletions) vanishedSourceConfirmer { return nil }},
		"no vanished reader": {reader: true},
		"unreadable marker": {confirmer: func(d *ControllerSourceDeletions) vanishedSourceConfirmer {
			return &c8Confirmer{ControllerSourceDeletions: d, loadErr: errUnavailable}
		}, want: errUnavailable},
		"unconfirmed absence": {confirmer: func(d *ControllerSourceDeletions) vanishedSourceConfirmer {
			return &c8Confirmer{ControllerSourceDeletions: d, confirmErr: errUnavailable}
		}, want: errUnavailable},
		"unreadable records": {confirmer: func(d *ControllerSourceDeletions) vanishedSourceConfirmer {
			return &c8Confirmer{ControllerSourceDeletions: d, storedErr: errUnavailable}
		}, want: errUnavailable},
		"pending work without stored records": {
			confirmer: func(d *ControllerSourceDeletions) vanishedSourceConfirmer {
				return &c8Confirmer{ControllerSourceDeletions: d, notStored: true}
			},
			want: errSourceDeletionPending,
		},
		"deletion still advancing": {
			confirmer: func(d *ControllerSourceDeletions) vanishedSourceConfirmer {
				return &c8Confirmer{ControllerSourceDeletions: d, stuck: true}
			},
			want:  errSourceDeletionPending,
			phase: SourceDeletionRevoking,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			c4Owned(t, f, source)
			source.vanished = true
			var confirmer vanishedSourceConfirmer = a.deletions
			if tc.confirmer != nil {
				confirmer = tc.confirmer(a.deletions)
			}
			if tc.reader {
				a.sources = struct{ ControllerSourceReader }{source}
			}
			err := a.ConfirmVanishedSource(ctx, c4DeleteRequest(), source.prov.Source, confirmer)
			requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			require.Equal(t, tc.phase, c8Load(t, a.deletions, source.prov.Ref()).Phase)
		})
	}
}

// c8GoneReader reports the sources in gone as vanished.
type c8GoneReader struct {
	gone   map[string]model.SourceRef
	err    error
	failed map[string]bool // source UIDs whose reads fail
	reads  int
	onRead func()
}

func (r *c8GoneReader) CaptureVanishedSource(_ context.Context, key model.ObjectKey) (model.SourceRef, error) {
	r.reads++
	if r.onRead != nil {
		r.onRead()
	}
	if r.err != nil || r.failed[key.UID] {
		return model.SourceRef{}, cmp.Or(r.err, errUnavailable)
	}
	if ref, ok := r.gone[key.UID]; ok {
		return ref, nil
	}
	return model.SourceRef{}, fmt.Errorf("%w: source still exists", model.ErrSourceChanged)
}

func templateSource(name, uid string) model.Provenance {
	p := withSource(sourceProvenance(), name, uid)
	p.Source.Kind = "DeploymentTemplate"
	return p
}

// c8Release runs p's deletion to a released FinalizerReady marker with no
// recorded outputs.
func c8Release(t *testing.T, d *ControllerSourceDeletions, p model.Provenance) {
	t.Helper()
	c8Cleanup(t, d, p.Ref())
	c8Finish(t, d, p.Ref())
}

// c8Finish completes ref's settled cleanup and releases its finalizer.
func c8Finish(t *testing.T, d *ControllerSourceDeletions, ref model.SourceRef) {
	t.Helper()
	st, err := d.BeginSourceDeletion(t.Context(), refProvenance(ref))
	require.NoError(t, err)
	require.NoError(t, d.CompleteSourceCleanup(t.Context(), st))
	st, err = d.BeginSourceDeletion(t.Context(), refProvenance(ref))
	require.NoError(t, err)
	require.Equal(t, SourceDeletionFinalizerReady, st.Phase)
	require.NoError(t, d.ReleaseSourceFinalizer(t.Context(), st))
}

func hasMarker(t *testing.T, d *ControllerSourceDeletions, p model.Provenance) bool {
	t.Helper()
	return c8Load(t, d, p.Ref()).Phase != ""
}

func goneReader(sources ...model.Provenance) *c8GoneReader {
	r := &c8GoneReader{gone: map[string]model.SourceRef{}}
	for _, p := range sources {
		r.gone[p.Source.UID] = p.Ref()
	}
	return r
}

// collect runs one bounded marker collection and returns how many it removed.
func collect(t *testing.T, d *ControllerSourceDeletions, reader VanishedSourceReader) int {
	t.Helper()
	removed, err := d.CollectSourceDeletionMarkers(t.Context(), reader, 10)
	require.NoError(t, err)
	return removed
}

func TestC8CollectSourceDeletionMarkers(t *testing.T) {
	tmpl := templateSource("web", sourceUID)
	ownedByTmpl := sourceB
	ownedByTmpl.Owners = []model.ObjectKey{tmpl.Source}

	t.Run("settled marker of a vanished template is removed once", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		c8Release(t, d, tmpl)
		reader := goneReader(tmpl)
		require.Equal(t, 1, collect(t, d, reader))
		require.False(t, hasMarker(t, d, tmpl))
		require.Zero(t, collect(t, d, reader))
		require.Equal(t, 1, reader.reads, "nothing left to read")
	})

	held := map[string]func(t *testing.T, s *Store) (release func()){
		"revoked record of the source": func(t *testing.T, s *Store) func() {
			createSource(t, s, sourceApproval(tmpl))
			return func() { dropStored(t, s, model.RecordType) }
		},
		"record naming the source as owner": func(t *testing.T, s *Store) func() {
			createSource(t, s, sourceApproval(ownedByTmpl))
			return func() { dropStored(t, s, model.RecordType) }
		},
		"operation of a sealed record": func(t *testing.T, s *Store) func() {
			c8Complete(t, s, claimWrite(t, s, sourceApproval(tmpl), ownedWrite, ownedResource))
			return func() {}
		},
	}
	for name, setup := range held {
		t.Run("holds while "+name+" remains", func(t *testing.T) {
			s, d, _ := c8Deletions(t)
			release := setup(t, s)
			c8Release(t, d, tmpl)
			var ops []database.Object
			if name == "operation of a sealed record" {
				// Retention removed the record but not yet its operation.
				ops = storedObjects(t, s, model.OperationType)
				require.NotEmpty(t, ops)
				dropStored(t, s, model.RecordType)
			}
			reader := goneReader(tmpl)
			require.Zero(t, collect(t, d, reader))
			require.True(t, hasMarker(t, d, tmpl))
			require.Zero(t, reader.reads, "a held marker costs no trusted read")

			release()
			dropStored(t, s, model.OperationType)
			require.Equal(t, 1, collect(t, d, reader))
			require.False(t, hasMarker(t, d, tmpl))
			restoreStored(t, s, ops)
		})
	}

	// Records stored after release are in no sealed set or receipt, so only
	// their bindings hold the marker.
	for name, p := range map[string]model.Provenance{
		"the source":          tmpl,
		"the source as owner": ownedByTmpl,
	} {
		t.Run("holds while an unsealed record naming "+name+" remains", func(t *testing.T) {
			s, d, _ := c8Deletions(t)
			c8Release(t, d, tmpl)
			require.Empty(t, sealedRecords(t, d, tmpl))
			createSource(t, s, sourceApproval(p))
			reader := goneReader(tmpl)
			require.Zero(t, collect(t, d, reader))
			dropStored(t, s, model.RecordType)
			require.Equal(t, 1, collect(t, d, reader))
		})
	}

	t.Run("keeps a marker whose finalizer is not released", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		c8Cleanup(t, d, tmpl.Ref())
		reader := goneReader(tmpl)
		require.Zero(t, collect(t, d, reader))
		require.True(t, hasMarker(t, d, tmpl))
		require.Zero(t, reader.reads)
	})

	t.Run("holds while an inventory entry of the source remains", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		recordOutput(t, s, sourceApproval(tmpl), ownedResource)
		inventory := dropStored(t, s, model.InventoryType)
		dropStored(t, s, model.OperationType, model.RecordType)
		c8Release(t, d, tmpl)
		restoreStored(t, s, inventory)
		reader := goneReader(tmpl)
		require.Zero(t, collect(t, d, reader))
		require.True(t, hasMarker(t, d, tmpl))
		dropStored(t, s, model.InventoryType)
		require.Equal(t, 1, collect(t, d, reader))
	})

	t.Run("holds while a pending inventory mutation of a sealed record remains", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		w := claimWrite(t, s, sourceApproval(tmpl), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		st, err := d.BeginSourceDeletion(t.Context(), tmpl)
		require.NoError(t, err)
		require.Contains(t, sealedRecords(t, d, tmpl), w.record.ID)
		require.NoError(t, d.RevokeSourceWork(t.Context(), st))
		// Retention removed the record and operation; only the entry is left.
		inventory := dropStored(t, s, model.InventoryType)
		dropStored(t, s, model.OperationType, model.RecordType)
		require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
		c8Finish(t, d, tmpl.Ref())
		restoreStored(t, s, inventory)
		var entry model.InventoryEntry
		require.NoError(t, inventory[0].As(&entry))
		require.Nil(t, entry.Owned, "only the sealed pending holder can hold the marker")

		reader := goneReader(tmpl)
		require.Zero(t, collect(t, d, reader))
		dropStored(t, s, model.InventoryType)
		require.Equal(t, 1, collect(t, d, reader))
	})

	t.Run("holds while a receipt's delete operation remains", func(t *testing.T) {
		s, d, now := c8Deletions(t)
		w := claimWrite(t, s, sourceApproval(tmpl), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		require.NoError(t, saveResource(s, ownedResource))
		_, err := w.confirm(s, ownedResource)
		require.NoError(t, err)
		c8Complete(t, s, w)
		st := c8Cleanup(t, d, tmpl.Ref())
		*now = now.Add(time.Minute)
		exec := &c8Executor{t: t, store: s, prov: &tmpl}
		d.outputs = exec
		requirePending(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
		st, err = d.BeginSourceDeletion(t.Context(), tmpl)
		require.NoError(t, err)
		require.NoError(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
		c8Finish(t, d, tmpl.Ref())
		require.Len(t, exec.deletes, 1)
		deleteRecord := exec.deletes[0].record.ID
		require.NotContains(t, sealedRecords(t, d, tmpl), deleteRecord, "the delete-only record is held only by its receipt")

		// Retention removed every record and the sealed record's operation.
		dropStored(t, s, model.RecordType)
		var kept []database.Object
		for _, obj := range dropStored(t, s, model.OperationType) {
			var op struct {
				RecordID string `json:"recordId"`
			}
			require.NoError(t, obj.As(&op))
			if op.RecordID == deleteRecord {
				kept = append(kept, obj)
			}
		}
		require.Len(t, kept, 1)
		restoreStored(t, s, kept)

		reader := goneReader(tmpl)
		require.Zero(t, collect(t, d, reader))
		dropStored(t, s, model.OperationType)
		require.Equal(t, 1, collect(t, d, reader))
	})

	t.Run("keeps markers it cannot confirm", func(t *testing.T) {
		for name, reader := range map[string]*c8GoneReader{
			"source still exists": goneReader(),
			"another incarnation": {gone: map[string]model.SourceRef{sourceUID: templateSource("api", sourceUID).Ref()}},
			"another cluster": {gone: map[string]model.SourceRef{sourceUID: func() model.SourceRef {
				ref := tmpl.Ref()
				ref.ClusterID = "other-cluster"
				return ref
			}()}},
		} {
			t.Run(name, func(t *testing.T) {
				_, d, _ := c8Deletions(t)
				c8Release(t, d, tmpl)
				require.Zero(t, collect(t, d, reader))
				require.True(t, hasMarker(t, d, tmpl))
			})
		}
	})

	t.Run("reports failed reads once and keeps the markers", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		other := templateSource("api", "78787878-7878-4787-8787-787878787878")
		c8Release(t, d, tmpl)
		c8Release(t, d, other)
		removed, err := d.CollectSourceDeletionMarkers(t.Context(), &c8GoneReader{err: errUnavailable}, 10)
		require.ErrorIs(t, err, errUnavailable)
		require.ErrorContains(t, err, "2 deletion marker source reads failed")
		require.Zero(t, removed)
		require.True(t, hasMarker(t, d, tmpl))
		require.True(t, hasMarker(t, d, other))
		for _, limit := range []int{0, -1} {
			removed, err = d.CollectSourceDeletionMarkers(t.Context(), goneReader(tmpl), limit)
			require.NoError(t, err)
			require.Zero(t, removed, "no reads, no removals")
		}
		removed, err = d.CollectSourceDeletionMarkers(t.Context(), nil, 10)
		require.NoError(t, err)
		require.Zero(t, removed)
	})

	t.Run("recreated namespace still confirms the vanished UID", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		c8Release(t, d, tmpl)
		ref := tmpl.Ref()
		ref.Namespace.UID = ownerUID
		require.Equal(t, 1, collect(t, d, &c8GoneReader{gone: map[string]model.SourceRef{sourceUID: ref}}))
	})

	t.Run("a recreated template keeps its own marker", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		c8Release(t, d, tmpl)
		recreated := templateSource("web", "67676767-6767-4676-8676-676767676767")
		createSource(t, s, sourceApproval(recreated))
		_, err := d.BeginSourceDeletion(t.Context(), recreated)
		require.NoError(t, err)
		require.Equal(t, 1, collect(t, d, goneReader(tmpl, recreated)))
		require.False(t, hasMarker(t, d, tmpl))
		require.True(t, hasMarker(t, d, recreated), "only FinalizerReady markers are collected")
	})

	t.Run("only template markers are collected", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		resource := templateSource("web", sourceUID)
		resource.Source.Kind = "DeploymentResource"
		c8Release(t, d, resource)
		reader := goneReader(resource)
		require.Zero(t, collect(t, d, reader))
		require.Zero(t, reader.reads)
	})

	t.Run("a marker changed since it was read is kept", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		c8Release(t, d, tmpl)
		reader := goneReader(tmpl)
		reader.onRead = func() {
			obj, err := s.db.Get(t.Context(), sourceDeletionKey(sourceDeletionID(tmpl.ClusterID, tmpl.Namespace, tmpl.Source.UID)))
			require.NoError(t, err)
			require.NoError(t, s.db.Save(t.Context(), obj))
		}
		require.Zero(t, collect(t, d, reader))
		require.True(t, hasMarker(t, d, tmpl))
		reader.onRead = nil
		require.Equal(t, 1, collect(t, d, reader))
	})

	t.Run("reads are bounded", func(t *testing.T) {
		_, d, now := c8Deletions(t)
		var all []model.Provenance
		for i, uid := range []string{sourceUID, "78787878-7878-4787-8787-787878787878", "89898989-8989-4898-8898-898989898989"} {
			p := templateSource(fmt.Sprintf("web-%d", i), uid)
			c8Release(t, d, p)
			*now = now.Add(time.Minute)
			all = append(all, p)
		}
		reader := goneReader(all...)
		removed, err := d.CollectSourceDeletionMarkers(t.Context(), reader, 2)
		require.NoError(t, err)
		require.Equal(t, 2, removed)
		require.Equal(t, 2, reader.reads)
		require.True(t, hasMarker(t, d, all[2]), "the newest marker waits for the next run")
		removed, err = d.CollectSourceDeletionMarkers(t.Context(), reader, 2)
		require.NoError(t, err)
		require.Equal(t, 1, removed)
	})

	// Each pass resumes after the last marker it read, so an oldest group the
	// reader cannot read does not consume every pass's budget.
	t.Run("unreadable markers do not starve later ones", func(t *testing.T) {
		_, d, now := c8Deletions(t)
		uids := []string{sourceUID, "78787878-7878-4787-8787-787878787878", "89898989-8989-4898-8898-898989898989", "9a9a9a9a-9a9a-49a9-89a9-9a9a9a9a9a9a"}
		var all []model.Provenance
		for i, uid := range uids {
			p := templateSource(fmt.Sprintf("web-%d", i), uid)
			c8Release(t, d, p)
			*now = now.Add(time.Minute)
			all = append(all, p)
		}
		reader := goneReader(all...)
		reader.failed = map[string]bool{uids[0]: true, uids[1]: true}
		removed, err := d.CollectSourceDeletionMarkers(t.Context(), reader, 2)
		require.ErrorIs(t, err, errUnavailable)
		require.Zero(t, removed)
		removed, err = d.CollectSourceDeletionMarkers(t.Context(), reader, 2)
		require.NoError(t, err)
		require.Equal(t, 2, removed)
		require.False(t, hasMarker(t, d, all[3]))
		_, err = d.CollectSourceDeletionMarkers(t.Context(), reader, 2)
		require.ErrorIs(t, err, errUnavailable, "the window wraps to the oldest markers again")
		require.True(t, hasMarker(t, d, all[0]), "an unreadable marker is retained")
		require.Equal(t, 6, reader.reads)
	})
}

// The host's poll collects markers at most once per interval, and a failed
// collection is retried at the next one.
func TestControllerHostCollectsMarkersHourly(t *testing.T) {
	h, sources := newDeleteHost(t, authz.ModeEnforce)
	sources.terminating, sources.vanished = false, true
	clock := clocktesting.NewFakeClock(time.Now())
	h.clock = clock
	tmpl := sources.prov
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	poll := func(d time.Duration) {
		require.Eventually(t, clock.HasWaiters, 5*time.Second, time.Millisecond)
		clock.Step(d)
		require.Eventually(t, clock.HasWaiters, 5*time.Second, time.Millisecond)
	}

	poll(0)
	c8Release(t, h.deletions, tmpl)
	poll(controllerHostPollInterval)
	require.True(t, hasMarker(t, h.deletions, tmpl), "collection runs at most once per interval")
	sources.err = errUnavailable
	poll(controllerMarkerGCInterval)
	require.True(t, hasMarker(t, h.deletions, tmpl), "a failed collection keeps the marker")
	sources.err = nil
	poll(controllerMarkerGCInterval)
	require.False(t, hasMarker(t, h.deletions, tmpl))
	cancel()
	require.NoError(t, <-done)
}

func sealedRecords(t *testing.T, d *ControllerSourceDeletions, p model.Provenance) []string {
	t.Helper()
	m, _, err := d.read(t.Context(), p.ClusterID, p.Namespace, p.Source.UID)
	require.NoError(t, err)
	require.NotNil(t, m)
	return m.SealedRecords
}

// c8DeletingReader is a trusted reader whose sources are no longer terminating
// on the API server; it delegates vanished reads to c8GoneReader.
type c8DeletingReader struct {
	c8GoneReader
}

func (r *c8DeletingReader) CaptureDeletingSource(context.Context, model.ObjectKey) (model.SourceRef, error) {
	return model.SourceRef{}, fmt.Errorf("%w: source is gone", model.ErrSourceChanged)
}

func TestC8ReadTrustedDeletionRefOnlyTemplatesVanish(t *testing.T) {
	tmpl := templateSource("gone", "7d7d7d7d-0000-4000-8000-000000000001")
	deployment := withSource(sourceProvenance(), "gone", "7d7d7d7d-0000-4000-8000-000000000002")
	require.NotEqual(t, tmpl.Source.Kind, deployment.Source.Kind)
	reader := &c8DeletingReader{c8GoneReader{gone: map[string]model.SourceRef{
		tmpl.Source.UID:       tmpl.Ref(),
		deployment.Source.UID: deployment.Ref(),
	}}}

	ref, vanished, err := readTrustedDeletionRef(t.Context(), reader, tmpl.Source)
	require.NoError(t, err)
	require.True(t, vanished)
	require.Equal(t, tmpl.Ref(), ref)

	_, _, err = readTrustedDeletionRef(t.Context(), reader, deployment.Source)
	require.ErrorIs(t, err, model.ErrSourceChanged)
	require.Equal(t, 1, reader.reads, "only a template may be confirmed vanished")
}

func TestC8DeletionProvenanceFailsClosed(t *testing.T) {
	t.Run("inconsistent stored records deny without a live fallback", func(t *testing.T) {
		f, a, source, ctx := c4Authority(t)
		c4Owned(t, f, source)
		other := source.prov
		other.Namespace.UID = "0e0e0e0e-0000-4000-8000-000000000001"
		approval := sourceApproval(other)
		approval.Submitter = adapterControllerComponent
		createSource(t, f.store, approval)
		before := len(storedObjects(t, f.store, model.RecordType))

		_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		require.Len(t, storedObjects(t, f.store, model.RecordType), before, "no delete-only record")
	})
	t.Run("live capture must match the first trusted read", func(t *testing.T) {
		f, a, source, ctx := c4Authority(t)
		c4Owned(t, f, source)
		dropStored(t, f.store, model.OperationType, model.RecordType)
		dropStored(t, f.store, model.InventoryType)
		raced := source.prov.Ref()
		raced.Namespace.UID = "0e0e0e0e-0000-4000-8000-000000000002"
		source.deletingRef = &raced
		source.onDeleting = func() {
			source.onDeleting = func() { source.deletingRef = nil }
		}

		_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		require.ErrorContains(t, err, "live capture differs from the trusted source read")
		require.Empty(t, storedObjects(t, f.store, model.RecordType))
	})
	t.Run("live capture failure without stored records", func(t *testing.T) {
		f, a, source, ctx := c4Authority(t)
		c4Owned(t, f, source)
		dropStored(t, f.store, model.OperationType, model.RecordType)
		source.fail(errOwnerUnreadable)
		_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
		require.ErrorIs(t, err, errOwnerUnreadable)
		require.Empty(t, storedObjects(t, f.store, model.RecordType))
	})
}

// markerReadFailsDB serves the first after reads of the marker at key and
// fails every later one.
type markerReadFailsDB struct {
	database.Client
	key   string
	after int
}

func (d *markerReadFailsDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	if id == d.key {
		if d.after == 0 {
			return nil, errors.New("read failed")
		}
		d.after--
	}
	return d.Client.Get(ctx, id, opts...)
}
