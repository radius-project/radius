// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

func TestC3AdoptionFinishesReplacementWithLiveProof(t *testing.T) {
	for _, replica := range []string{"fresh", "failed publisher"} {
		t.Run(replica, func(t *testing.T) {
			h := newC3RevisionHost(t)
			s := h.fixture.store
			require.NoError(t, h.publish(t, h.config, s))
			retired, err := h.issue(t)
			require.NoError(t, err)
			cleanup := createSource(t, s, deleteOnlyApproval(h.source.prov))
			queued := queueAs(t, s, retired.ID, adapterControllerComponent)
			h.source.prov.Namespace.UID = ownerUID
			h.authority.VerifyNamespace = func(_ context.Context, key model.NamespaceKey) error {
				if key != h.source.prov.Namespace {
					return model.ErrSourceChanged
				}
				return nil
			}
			require.Error(t, h.publish(t, h.config, &c3MappingStore{Store: s, failure: "revoke"}))
			current := createSource(t, s, h.approval(t))
			currentOperation := queueAs(t, s, current.ID, adapterControllerComponent)
			currentCleanup := createSource(t, s, deleteOnlyApproval(h.source.prov))
			if replica == "fresh" {
				h = newRevisionReplica(t, h)
			}
			require.NoError(t, h.authority.AdoptControllerMappings(t.Context(), h.config, h.identities(), h.install))
			require.Equal(t, model.RecordRevoked, recordStatus(t, s, retired.ID))
			require.Equal(t, model.RecordRevoked, recordStatus(t, s, cleanup.ID))
			require.Equal(t, model.OperationCancelled, stored(t, s, queued).Operation.Status)
			require.Equal(t, model.RecordActive, recordStatus(t, s, current.ID))
			require.Equal(t, model.RecordActive, recordStatus(t, s, currentCleanup.ID))
			require.Equal(t, model.OperationQueued, stored(t, s, currentOperation).Operation.Status)
		})
	}
}

func TestC3AdoptionRechecksConcurrentPublication(t *testing.T) {
	for _, changed := range []string{"revision", "generation"} {
		t.Run(changed, func(t *testing.T) {
			h := newC3RevisionHost(t)
			require.NoError(t, h.publish(t, h.config, h.fixture.store))
			replica := newRevisionReplica(t, h)
			h.authority.authority.options.Store = &c3AdoptionRaceStore{Store: h.fixture.store, advance: func() {
				if changed == "revision" {
					require.NoError(t, replica.publish(t, authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}}, h.fixture.store))
				} else {
					state, etag, err := h.fixture.store.ReadControllerMappingState(t.Context())
					require.NoError(t, err)
					state.TargetGeneration++
					require.NoError(t, h.fixture.store.CompareAndSwapControllerMappingState(t.Context(), etag, state))
					_, err = h.fixture.store.AdvancePolicyGeneration(t.Context(), state.TargetGeneration)
					require.NoError(t, err)
				}
			}}
			require.Error(t, h.authority.AdoptControllerMappings(t.Context(), h.config, h.identities(), h.install))
			require.Error(t, h.authority.mappingPublicationErr)
		})
	}
}

func TestC3AdoptionRequiresLiveNamespaceProof(t *testing.T) {
	h := newC3RevisionHost(t)
	require.NoError(t, h.publish(t, h.config, h.fixture.store))
	current, err := h.issue(t)
	require.NoError(t, err)
	h.authority.VerifyNamespace = nil
	require.Error(t, h.authority.AdoptControllerMappings(t.Context(), h.config, h.identities(), h.install))
	require.Equal(t, model.RecordActive, recordStatus(t, h.fixture.store, current.ID))
}

type c3AdoptionRaceStore struct {
	*Store
	advance func()
}

func (s *c3AdoptionRaceStore) CheckControllerMappingRevision(ctx context.Context, mappings authz.NamespaceMappings) (ControllerMappingState, error) {
	state, err := s.Store.CheckControllerMappingRevision(ctx, mappings)
	if s.advance != nil {
		advance := s.advance
		s.advance = nil
		advance()
	}
	return state, err
}

func TestC3RecoveryGenerationBounds(t *testing.T) {
	for _, invalid := range []string{"cluster", "missing state", "zero", "future"} {
		t.Run(invalid, func(t *testing.T) {
			h := newC3RevisionHost(t)
			s := h.fixture.store
			require.NoError(t, h.publish(t, h.config, s))
			state, err := s.ReadPublishedControllerMappings(t.Context())
			require.NoError(t, err)
			cluster, generation := sourceCluster, state.TargetGeneration
			switch invalid {
			case "cluster":
				cluster = ""
			case "missing state":
				require.NoError(t, s.db.Delete(t.Context(), controllerMappingStateKey))
			case "zero":
				generation = 0
			case "future":
				generation++
			}
			_, err = s.RecoverControllerMappings(t.Context(), cluster, generation, h.identities(), h.authority.VerifyNamespace)
			require.Error(t, err)
		})
	}
}

func TestC3RecoveryStaleCapPreservesNewerWork(t *testing.T) {
	h := newC3RevisionHost(t)
	s := h.fixture.store
	require.NoError(t, h.publish(t, h.config, s))
	old, err := h.issue(t)
	require.NoError(t, err)
	narrow := authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}}
	require.Error(t, h.publish(t, narrow, &c3MappingStore{Store: s, failure: "revoke"}))
	target := h.snapshot.PolicyGeneration
	current := createSource(t, s, h.approval(t))
	currentOp := claimAs(t, s, current.ID, adapterControllerComponent, "")
	other := h.approval(t)
	other.Provenance.ClusterID = "another-cluster"
	foreign := createSource(t, s, other)
	_, err = s.AdvancePolicyGeneration(t.Context(), target+1)
	require.NoError(t, err)
	state, etag, err := s.ReadControllerMappingState(t.Context())
	require.NoError(t, err)
	state.TargetGeneration++
	require.NoError(t, s.CompareAndSwapControllerMappingState(t.Context(), etag, state))
	ids, err := s.RecoverControllerMappings(t.Context(), sourceCluster, target, h.identities(), h.authority.VerifyNamespace)
	require.NoError(t, err)
	require.Equal(t, []string{old.ID}, ids)
	require.Equal(t, model.RecordActive, recordStatus(t, s, current.ID), "retry must not widen its captured generation cap")
	require.Equal(t, model.OperationRunning, stored(t, s, currentOp.Envelope).Operation.Status)
	require.Equal(t, model.RecordActive, recordStatus(t, s, foreign.ID))
}

func TestC3AdoptionCompletesFailedRevocation(t *testing.T) {
	for _, replica := range []string{"fresh", "failed publisher"} {
		t.Run(replica, func(t *testing.T) {
			h := newC3RevisionHost(t)
			s := h.fixture.store
			require.NoError(t, h.publish(t, h.config, s))
			record, err := h.issue(t)
			require.NoError(t, err)
			queued := queueAs(t, s, record.ID, adapterControllerComponent)
			narrow := authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}}
			require.Error(t, h.publish(t, narrow, &c3MappingStore{Store: s, failure: "revoke"}))
			if replica == "fresh" {
				h = newRevisionReplica(t, h)
			}
			require.NoError(t, h.authority.AdoptControllerMappings(t.Context(), narrow, h.identities(), h.install))
			bound := record.Approval.Bounds[0]
			claim, claimErr := s.ClaimOperation(t.Context(), queued, adapterControllerComponent, model.RoutedWork{
				ResourceID: bound.Target, Action: bound.Action, Input: writeInput(bound.Target),
			}, DefaultLeaseDuration)
			require.Nil(t, claim)
			require.Equal(t, model.RecordRevoked, recordStatus(t, s, record.ID))
			require.ErrorIs(t, claimErr, ErrNotActive)
		})
	}
}

func TestC3AdoptionRetriesScanAndCascadeBeforeReadiness(t *testing.T) {
	for _, failure := range []string{"scan", "cascade"} {
		for _, replica := range []string{"fresh", "failed publisher"} {
			t.Run(failure+"/"+replica, func(t *testing.T) {
				h := newC3RevisionHost(t)
				s := h.fixture.store
				require.NoError(t, h.publish(t, h.config, s))
				old, err := h.issue(t)
				require.NoError(t, err)
				queued := queueAs(t, s, old.ID, adapterControllerComponent)
				held := claimAs(t, s, old.ID, adapterControllerComponent, "")
				cleanup := createSource(t, s, deleteOnlyApproval(h.source.prov))
				db := s.db
				if failure == "scan" {
					s.db = &cleanupFailureDB{Client: db, queryErr: errUnavailable}
				} else {
					s.db = &revocationFailureDB{Client: db, operations: []string{queued.OperationID, held.Envelope.OperationID}}
				}
				narrow := authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}}
				require.ErrorIs(t, h.publish(t, narrow, s), errUnavailable)
				if replica == "fresh" {
					h = newRevisionReplica(t, h)
				}
				called := false
				err = h.authority.AdoptControllerMappings(t.Context(), narrow, h.identities(), func(context.Context, NamespacePolicySnapshot) error {
					called = true
					return nil
				})
				require.ErrorIs(t, err, errUnavailable)
				require.False(t, called, "failed recovery must not publish readiness")
				require.Error(t, h.authority.mappingPublicationErr)
				_, err = h.issue(t)
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
				s.db = db
				// These records are not affected by digest-only recovery.
				current := createSource(t, s, h.approval(t))
				currentOp := queueAs(t, s, current.ID, adapterControllerComponent)
				state, etag, err := s.ReadControllerMappingState(t.Context())
				require.NoError(t, err)
				require.NoError(t, h.authority.AdoptControllerMappings(t.Context(), narrow, h.identities(), h.install))
				require.NoError(t, h.authority.AdoptControllerMappings(t.Context(), narrow, h.identities(), h.install), "recovery is idempotent")
				require.NoError(t, h.authority.mappingPublicationErr)
				require.Equal(t, model.RecordRevoked, recordStatus(t, s, old.ID))
				for _, operation := range []model.Envelope{queued, held.Envelope} {
					require.Equal(t, model.OperationCancelled, stored(t, s, operation).Operation.Status)
				}
				bound := old.Approval.Bounds[0]
				_, err = s.ClaimOperation(t.Context(), queued, adapterControllerComponent, model.RoutedWork{
					ResourceID: bound.Target, Action: bound.Action, Input: writeInput(bound.Target),
				}, DefaultLeaseDuration)
				require.ErrorIs(t, err, ErrNotActive)
				_, err = s.ExtendLease(t.Context(), held.Envelope, adapterControllerComponent, held.Attempt, DefaultLeaseDuration)
				require.ErrorIs(t, err, ErrNotActive)
				require.Equal(t, model.RecordActive, recordStatus(t, s, cleanup.ID))
				require.Equal(t, model.RecordActive, recordStatus(t, s, current.ID))
				require.Equal(t, model.OperationQueued, stored(t, s, currentOp).Operation.Status)
				after, afterETag, err := s.ReadControllerMappingState(t.Context())
				require.NoError(t, err)
				require.Equal(t, state, after)
				require.Equal(t, etag, afterETag, "adoption recovery must not advance committed intent")
			})
		}
	}
}
