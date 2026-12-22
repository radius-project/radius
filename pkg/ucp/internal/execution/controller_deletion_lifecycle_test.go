// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

// This backend simulates durable UCP markers and verified deletion receipts.
// It is not B persistence, a production creation fence, or an installed delete
// transport. New client instances share only this simulated durable state.
type c4DeletionBackend struct {
	state         SourceDeletionState
	store         *Store
	revocation    []string
	revoked       bool
	verifiedEmpty bool
	deleted       map[string]bool
	deleteCount   map[string]int
	finalizer     bool
	releases      int
	settling      bool
	authorize     func(context.Context, model.OwnedOutput) error
}

type c4DeletionLifecycle struct {
	backend *c4DeletionBackend
	fault   string
	after   bool
}

func (s *c4DeletionLifecycle) fail(step string, after bool) error {
	if s.fault == step && s.after == after {
		return errUnavailable
	}
	return nil
}

func (s *c4DeletionLifecycle) check(state SourceDeletionState) error {
	if state.Source != s.backend.state.Source || state.Revision != s.backend.state.Revision || state.Phase != s.backend.state.Phase {
		return fmt.Errorf("stale deletion checkpoint")
	}
	return nil
}

func (s *c4DeletionLifecycle) advance() {
	revision, _ := strconv.Atoi(s.backend.state.Revision)
	s.backend.state.Revision = strconv.Itoa(revision + 1)
}

func (s *c4DeletionLifecycle) BeginSourceDeletion(_ context.Context, source model.Provenance) (SourceDeletionState, error) {
	if err := s.fail("begin", false); err != nil {
		return SourceDeletionState{}, err
	}
	b := s.backend
	if b.state.Phase == "" {
		b.state.Source, b.state.Revision, b.state.Phase = source.Ref(), "1", SourceDeletionRevoking
		b.state.Owners = slices.Clone(source.Owners)
	}
	if err := s.fail("begin", true); err != nil {
		return SourceDeletionState{}, err
	}
	state := b.state
	state.Owners = slices.Clone(state.Owners)
	state.Outputs = slices.Clone(state.Outputs)
	state.Completed = slices.Clone(state.Completed)
	return state, nil
}

func (s *c4DeletionLifecycle) LoadSourceDeletion(_ context.Context, source model.SourceRef) (SourceDeletionState, bool, error) {
	if err := s.fail("load", false); err != nil {
		return SourceDeletionState{}, false, err
	}
	b := s.backend
	if b.state.Phase == "" || b.state.Source != source {
		return SourceDeletionState{}, false, nil
	}
	state := b.state
	state.Owners = slices.Clone(state.Owners)
	state.Outputs = slices.Clone(state.Outputs)
	state.Completed = slices.Clone(state.Completed)
	return state, true, nil
}

func (s *c4DeletionLifecycle) CheckSourceCreation(_ context.Context, approval model.Approval) error {
	p := approval.Provenance
	state := s.backend.state
	if p == nil || state.Phase == "" || p.ClusterID != state.Source.ClusterID || p.Namespace != state.Source.Namespace {
		return nil
	}
	source := p.Source.UID == state.Source.Source.UID
	owner := slices.ContainsFunc(p.Owners, func(o model.ObjectKey) bool { return o.UID == state.Source.Source.UID })
	if (source || owner) && !approval.DeleteOnly || source && state.Phase == SourceDeletionRevoking {
		return ErrNotAdmitted
	}
	return nil
}

func (s *c4DeletionLifecycle) RevokeSourceWork(ctx context.Context, state SourceDeletionState) error {
	if err := s.check(state); err != nil {
		return err
	}
	if err := s.fail("revoke", false); err != nil {
		return err
	}
	for _, id := range s.backend.revocation {
		if _, err := s.backend.store.revoke(ctx, id); err != nil {
			return err
		}
	}
	s.backend.revoked = true
	return s.fail("revoke", true)
}

func (s *c4DeletionLifecycle) AdvanceSourceCleanup(ctx context.Context, state SourceDeletionState) error {
	if err := s.check(state); err != nil {
		return err
	}
	if !s.backend.revoked || s.backend.state.PendingInventory {
		return errors.New("revocation or creation settlement is incomplete")
	}
	if s.backend.settling {
		return fmt.Errorf("%w: operation op-1 may still be held until its lease expires", errSourceDeletionPending)
	}
	if err := s.fail("advance", false); err != nil {
		return err
	}
	outputs, err := s.backend.store.ListOwnedOutputs(ctx, state.Source)
	if err != nil {
		return err
	}
	if len(outputs) == 0 && !s.backend.verifiedEmpty {
		return errors.New("no independent zero-work proof")
	}
	s.backend.state.Settlement = SourceInventoryFrozen
	if len(outputs) == 0 {
		s.backend.state.Settlement = SourceInventoryVerifiedEmpty
	}
	s.backend.state.Outputs = outputs
	s.backend.state.Phase = SourceDeletionCleanup
	s.advance()
	return s.fail("advance", true)
}

func (s *c4DeletionLifecycle) DeleteSourceOutput(ctx context.Context, state SourceDeletionState, output model.OwnedOutput, recoveryOnly bool) error {
	if err := s.check(state); err != nil {
		return err
	}
	if err := s.fail("delete", false); err != nil {
		return err
	}
	b := s.backend
	// This map stands for trusted operation-result recovery, not a provider
	// success flag. A lost response must not issue another deletion.
	if !b.deleted[output.ID] {
		if recoveryOnly {
			return model.ErrSourceChanged
		}
		if err := b.authorize(ctx, output); err != nil {
			return err
		}
		b.deleted[output.ID] = true
		b.deleteCount[output.ID]++
	}
	if err := s.fail("delete", true); err != nil {
		return err
	}
	if !slices.Contains(b.state.Completed, output.ID) {
		b.state.Completed = append(b.state.Completed, output.ID)
		s.advance()
	}
	return nil
}

func (s *c4DeletionLifecycle) CompleteSourceCleanup(_ context.Context, state SourceDeletionState) error {
	if err := s.check(state); err != nil {
		return err
	}
	if s.backend.state.PendingInventory {
		return errors.New("creation settlement is incomplete")
	}
	for _, output := range s.backend.state.Outputs {
		if !s.backend.deleted[output.ID] {
			return errors.New("no verified deletion receipt")
		}
	}
	if err := s.fail("complete", false); err != nil {
		return err
	}
	s.backend.state.Phase = SourceDeletionFinalizerReady
	s.advance()
	return s.fail("complete", true)
}

func (s *c4DeletionLifecycle) ReleaseSourceFinalizer(_ context.Context, state SourceDeletionState) error {
	if err := s.check(state); err != nil {
		return err
	}
	if s.backend.state.Phase != SourceDeletionFinalizerReady {
		return errors.New("finalizer release has no durable ready marker")
	}
	if err := s.fail("release", false); err != nil {
		return err
	}
	b := s.backend
	if b.finalizer {
		b.finalizer = false
		b.releases++
	}
	return s.fail("release", true)
}

func c4DeletionLifecycleFixture(t *testing.T) (*ControllerAuthority, *c4SourceFixture, context.Context, *c4DeletionBackend) {
	t.Helper()
	f, a, source, ctx := c4Authority(t)
	out := c4Owned(t, f, source)
	b := &c4DeletionBackend{
		store:       f.store,
		revocation:  []string{out.Evidence.RecordID},
		deleted:     map[string]bool{},
		deleteCount: map[string]int{},
		finalizer:   true,
		authorize: func(ctx context.Context, output model.OwnedOutput) error {
			records, err := a.DeriveSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source)
			if err != nil {
				return err
			}
			require.Len(t, records, 1)
			f.bounds = approvedBounds(records[0].Approval)
			return a.CheckSourceDeletionCallback(ctx, source.prov.Source,
				rootAnchor(t, f.store, records[0].ID),
				httptest.NewRequest(http.MethodDelete, output.ResourceID, nil))
		},
	}
	return a, source, ctx, b
}

func c4FinishDeletion(t *testing.T, a *ControllerAuthority, source *c4SourceFixture, ctx context.Context, b *c4DeletionBackend) {
	t.Helper()
	for range 6 {
		// A fresh client and no retained state simulate a restart at every step.
		lifecycle := &c4DeletionLifecycle{backend: b}
		released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
		require.NoError(t, err)
		if released {
			require.False(t, b.finalizer)
			return
		}
		require.True(t, b.finalizer)
	}
	t.Fatal("deletion lifecycle did not finish")
}

func TestC4DeletionLifecycleRestartsAndFailures(t *testing.T) {
	for _, step := range []string{"begin", "revoke", "advance", "delete", "complete", "release"} {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/after=%t", step, after), func(t *testing.T) {
				a, source, ctx, b := c4DeletionLifecycleFixture(t)
				lifecycle := &c4DeletionLifecycle{backend: b, fault: step, after: after}
				var err error
				for range 6 {
					var released bool
					released, err = a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
					require.False(t, released)
					if err != nil {
						break
					}
					require.True(t, b.finalizer)
				}
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
				if step != "release" || !after {
					require.True(t, b.finalizer, "failure must not release the finalizer")
				}
				c4FinishDeletion(t, a, source, ctx, b)
				c4FinishDeletion(t, a, source, ctx, b)
				require.Equal(t, 1, b.releases)
				for _, count := range b.deleteCount {
					require.Equal(t, 1, count, "lost responses must use bound operation recovery")
				}
				require.Equal(t, model.RecordRevoked, recordStatus(t, b.store, b.revocation[0]))
			})
		}
	}
}

func TestC4DeletionLifecyclePreservesCleanupDenial(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(strconv.FormatBool(unavailable), func(t *testing.T) {
			a, source, ctx, b := c4DeletionLifecycleFixture(t)
			lifecycle := &c4DeletionLifecycle{backend: b}
			_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
			require.NoError(t, err)
			policy := a.authority.options.Policy.(*authorityFixture)
			code := v1.CodeAuthorizationFailed
			if unavailable {
				policy.policyErr, code = errUnavailable, v1.CodeAuthorizationUnavailable
			} else {
				policy.denied = true
			}
			released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
			require.False(t, released)
			requireAuthorityCode(t, err, code)
			require.Empty(t, b.state.Completed)
			require.Empty(t, b.deleteCount)
			require.True(t, b.finalizer)
		})
	}
}

func TestC4DeletionLifecycleRejectsUnknownCleanup(t *testing.T) {
	for _, change := range []string{"pending", "empty", "empty finalizer", "another source", "another namespace", "foreign output", "foreign receipt", "duplicate output", "duplicate receipt", "missing revision", "unknown phase", "incomplete finalizer", "source unavailable", "no backend", "no backend after owner loss", "unsettled", "unknown settlement", "unsettled empty finalizer", "verified empty with outputs", "verified empty with receipt", "verified empty pending"} {
		t.Run(change, func(t *testing.T) {
			a, source, ctx, b := c4DeletionLifecycleFixture(t)
			var lifecycle SourceDeletionLifecycle = &c4DeletionLifecycle{backend: b}
			_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
			require.NoError(t, err)
			code := v1.CodeGrantScopeExceeded
			switch change {
			case "pending":
				b.state.PendingInventory = true
			case "empty":
				b.state.Outputs = nil
			case "empty finalizer":
				b.state.Outputs, b.state.Phase = nil, SourceDeletionFinalizerReady
			case "another source":
				source.prov.Source.UID = "77777777-7777-4777-8777-777777777777"
			case "another namespace":
				source.prov.Namespace.UID = "77777777-7777-4777-8777-777777777777"
			case "foreign output":
				b.state.Outputs[0].Origin.Source.UID = "77777777-7777-4777-8777-777777777777"
			case "foreign receipt":
				b.state.Completed = []string{ownerUID}
			case "duplicate output":
				b.state.Outputs = append(b.state.Outputs, b.state.Outputs[0])
			case "duplicate receipt":
				b.state.Completed = []string{b.state.Outputs[0].ID, b.state.Outputs[0].ID}
			case "missing revision":
				b.state.Revision, code = "", v1.CodeAuthorizationUnavailable
			case "unknown phase":
				b.state.Phase, code = "unknown", v1.CodeAuthorizationUnavailable
			case "incomplete finalizer":
				b.state.Phase = SourceDeletionFinalizerReady
			case "source unavailable":
				source.deletingErr, code = errUnavailable, v1.CodeAuthorizationUnavailable
			case "no backend":
				lifecycle, code = nil, v1.CodeAuthorizationUnavailable
			case "no backend after owner loss":
				source.err, lifecycle, code = errOwnerDeleted, nil, v1.CodeAuthorizationUnavailable
			case "unsettled":
				b.state.Settlement = SourceInventoryUnsettled
			case "unknown settlement":
				b.state.Settlement = "Settled"
			case "unsettled empty finalizer":
				b.state.Outputs, b.state.Settlement, b.state.Phase = nil, SourceInventoryUnsettled, SourceDeletionFinalizerReady
			case "verified empty with outputs":
				b.state.Settlement = SourceInventoryVerifiedEmpty
			case "verified empty with receipt":
				b.state.Settlement, b.state.Completed = SourceInventoryVerifiedEmpty, []string{b.state.Outputs[0].ID}
				b.state.Outputs = nil
			case "verified empty pending":
				b.state.Outputs, b.state.Settlement, b.state.PendingInventory = nil, SourceInventoryVerifiedEmpty, true
				b.state.Phase = SourceDeletionFinalizerReady
			}
			released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
			require.False(t, released)
			requireAuthorityCode(t, err, code)
			require.True(t, b.finalizer)
			require.Empty(t, b.deleteCount)
		})
	}
}

func TestC4DeletionLifecycleFenceAndFreshCleanup(t *testing.T) {
	a, source, ctx, b := c4DeletionLifecycleFixture(t)
	lifecycle := &c4DeletionLifecycle{backend: b}
	state, err := lifecycle.BeginSourceDeletion(ctx, source.prov)
	require.NoError(t, err)
	creation := sourceApproval(source.prov)
	require.ErrorIs(t, lifecycle.CheckSourceCreation(ctx, creation), ErrNotAdmitted)
	cleanup := creation
	cleanup.DeleteOnly = true
	require.ErrorIs(t, lifecycle.CheckSourceCreation(ctx, cleanup), ErrNotAdmitted)
	child := creation
	p := source.prov
	p.Source.UID, p.Source.Name = "77777777-7777-4777-8777-777777777777", "child"
	p.Owners = append([]model.ObjectKey{source.prov.Source}, p.Owners...)
	child.Provenance = &p
	require.NoError(t, p.Validate())
	require.ErrorIs(t, lifecycle.CheckSourceCreation(ctx, child), ErrNotAdmitted)

	_, err = a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
	require.NoError(t, err)
	require.NoError(t, lifecycle.CheckSourceCreation(ctx, cleanup))
	deletion, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
	require.NoError(t, err)
	require.Error(t, lifecycle.RevokeSourceWork(ctx, state), "a stale phase cannot revoke fresh cleanup")
	c4FinishDeletion(t, a, source, ctx, b)
	require.Equal(t, model.RecordActive, recordStatus(t, b.store, deletion.ID))
}

func TestC4DeletionLifecyclePendingBlocksPhaseAdvance(t *testing.T) {
	a, source, ctx, b := c4DeletionLifecycleFixture(t)
	b.state.PendingInventory = true
	lifecycle := &c4DeletionLifecycle{backend: b}
	released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
	require.False(t, released)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	require.Equal(t, SourceDeletionRevoking, b.state.Phase)
	require.True(t, b.revoked, "revocation precedes creation-settlement checks")
	require.True(t, b.finalizer)
	require.Empty(t, b.deleteCount)
}

func TestC4DeletionLifecycleUnsettledWorkIsProgress(t *testing.T) {
	a, source, ctx, b := c4DeletionLifecycleFixture(t)
	b.settling = true
	lifecycle := &c4DeletionLifecycle{backend: b}
	released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
	require.NoError(t, err, "unsettled work is retried without a refusal")
	require.False(t, released)
	require.Equal(t, SourceDeletionRevoking, b.state.Phase)
	require.True(t, b.finalizer)
	require.Empty(t, b.deleteCount)

	b.settling = false
	c4FinishDeletion(t, a, source, ctx, b)
	require.Equal(t, 1, b.releases)
}

func TestC4DeletionLifecyclePreservesPerOutputReceipts(t *testing.T) {
	a, source, ctx, b := c4DeletionLifecycleFixture(t)
	record, _, err := b.store.GetRecord(ctx, b.revocation[0])
	require.NoError(t, err)
	second := recordOutput(t, b.store, record.Approval, ownedResource+"-second")
	b.revocation = append(b.revocation, second.Evidence.RecordID)
	lifecycle := &c4DeletionLifecycle{backend: b}
	for range 2 {
		released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
		require.NoError(t, err)
		require.False(t, released)
	}
	require.Len(t, b.state.Completed, 1)
	completed := b.state.Completed[0]
	lifecycle = &c4DeletionLifecycle{backend: b, fault: "delete"}
	released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
	require.False(t, released)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	require.True(t, b.finalizer)
	require.Equal(t, []string{completed}, b.state.Completed)
	c4FinishDeletion(t, a, source, ctx, b)
	require.Len(t, b.state.Completed, 2)
	require.Equal(t, 1, b.deleteCount[completed], "completed outputs must not be deleted again")
	require.Equal(t, 1, b.deleteCount[second.ID])
}

func TestC4DeletionLifecycleFenceAtCreationRevalidation(t *testing.T) {
	_, source, ctx, b := c4DeletionLifecycleFixture(t)
	lifecycle := &c4DeletionLifecycle{backend: b}
	calls := 0
	approval := sourceApproval(source.prov)
	record, _, err := b.store.CreateSourceRecord(ctx, approval, policyGeneration(t, b.store, approval), time.Time{},
		func(ctx context.Context, approval model.Approval) error {
			calls++
			if calls == 2 {
				_, err := lifecycle.BeginSourceDeletion(ctx, source.prov)
				require.NoError(t, err)
			}
			return lifecycle.CheckSourceCreation(ctx, approval)
		})
	require.Nil(t, record)
	require.ErrorIs(t, err, ErrNotAdmitted)
	require.Equal(t, 2, calls)
	require.Equal(t, b.revocation, activeRecords(t, b.store),
		"a creation that races the fake fence must be revoked before admission returns")
}

var errOwnerDeleted = fmt.Errorf("%w: owner not found", model.ErrSourceChanged)

func TestC4DeletionLifecycleResumesMarkerAfterOwnerDeletion(t *testing.T) {
	// Steps taken before the owner disappears: Cleanup, Cleanup with a
	// receipt, and FinalizerReady.
	for _, steps := range []int{1, 2, 3} {
		t.Run(strconv.Itoa(steps), func(t *testing.T) {
			a, source, ctx, b := c4DeletionLifecycleFixture(t)
			for range steps {
				released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
				require.NoError(t, err)
				require.False(t, released)
			}
			require.GreaterOrEqual(t, source.deletingCalls, steps, "every initial step checks live termination")
			source.deletingCalls = 0
			source.err = errOwnerDeleted
			c4FinishDeletion(t, a, source, ctx, b)
			require.Equal(t, 1, b.releases)
			require.Positive(t, source.deletingCalls)
			for _, count := range b.deleteCount {
				require.Equal(t, 1, count)
			}
		})
	}
}

// Begin reads only the terminating source and namespace through the trusted
// reader. Owner bindings come from provenance B verified at issuance, so an
// owner that was deleted or cannot be read does not hold the finalizer.
func TestC8DeletionBeginsWithoutOwnerChain(t *testing.T) {
	for _, change := range []string{"owner deleted", "owner unreadable", "owner deleted after marker"} {
		t.Run(change, func(t *testing.T) {
			a, source, ctx, b := c4DeletionLifecycleFixture(t)
			if change == "owner deleted after marker" {
				_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
				require.NoError(t, err)
			}
			source.err = errOwnerDeleted
			if change == "owner unreadable" {
				source.err = errUnavailable
			}
			c4FinishDeletion(t, a, source, ctx, b)
			require.Positive(t, source.deletingCalls)
			require.Equal(t, 1, b.releases)
		})
	}
}

func TestC8DeletionBeginRequiresTrustedTerminatingSource(t *testing.T) {
	for _, change := range []string{"no reader", "source recreated", "reader unavailable", "namespace recreated", "invalid reader", "reader another source", "reader another cluster", "begin fails", "unauthenticated"} {
		t.Run(change, func(t *testing.T) {
			a, source, ctx, b := c4DeletionLifecycleFixture(t)
			lifecycle := &c4DeletionLifecycle{backend: b}
			for range 3 {
				_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
				require.NoError(t, err)
			}
			require.Equal(t, SourceDeletionFinalizerReady, b.state.Phase)
			source.err = errOwnerDeleted
			code := v1.CodeExecutionRecordNotActive
			switch change {
			case "no reader":
				a.sources, code = struct{ ControllerSourceReader }{source}, v1.CodeAuthorizationUnavailable
			case "source recreated":
				source.deletingErr = fmt.Errorf("%w: object identity differs", model.ErrSourceChanged)
			case "reader unavailable":
				source.deletingErr, code = errUnavailable, v1.CodeAuthorizationUnavailable
			case "namespace recreated":
				source.prov.Namespace.UID, code = "77777777-7777-4777-8777-777777777777", v1.CodeGrantScopeExceeded
			case "invalid reader":
				ref := source.prov.Ref()
				ref.Namespace.UID, code = "not-a-uid", v1.CodeGrantScopeExceeded
				source.deletingRef = &ref
			case "reader another source":
				ref := source.prov.Ref()
				ref.Source.UID, code = "77777777-7777-4777-8777-777777777777", v1.CodeGrantScopeExceeded
				source.deletingRef = &ref
			case "reader another cluster":
				ref := source.prov.Ref()
				ref.ClusterID, code = "other-cluster", v1.CodeGrantScopeExceeded
				source.deletingRef = &ref
			case "begin fails":
				lifecycle.fault, code = "begin", v1.CodeAuthorizationUnavailable
			case "unauthenticated":
				ctx, code = t.Context(), v1.CodeInvalidAuthenticationInfo
			}
			source.deletingCalls = 0
			phase := b.state.Phase
			released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, lifecycle)
			require.False(t, released)
			requireAuthorityCode(t, err, code)
			require.True(t, b.finalizer)
			require.Zero(t, b.releases)
			require.Equal(t, phase, b.state.Phase)
			if change == "unauthenticated" {
				require.Zero(t, source.deletingCalls, "authentication precedes marker recovery")
			}
		})
	}
}

func TestC4DeletionLifecycleVerifiedEmptyInventory(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(strconv.FormatBool(pending), func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			b := &c4DeletionBackend{store: f.store, finalizer: true, verifiedEmpty: true}
			b.state.PendingInventory = pending
			if pending {
				released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
				require.False(t, released)
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
				require.Equal(t, SourceDeletionRevoking, b.state.Phase)
				require.Equal(t, SourceInventoryUnsettled, b.state.Settlement)
				require.True(t, b.finalizer)
			} else {
				_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
				require.NoError(t, err)
				source.err = errOwnerDeleted
				c4FinishDeletion(t, a, source, ctx, b)
				require.Equal(t, SourceInventoryVerifiedEmpty, b.state.Settlement)
				require.Equal(t, 1, b.releases)
			}
			require.Empty(t, b.state.Outputs)
			require.Empty(t, b.deleteCount)
		})
	}
}

func TestC4DeletionInventoryIDsUseCanonicalEquality(t *testing.T) {
	for _, change := range []string{"receipt case", "duplicate output case", "duplicate receipt case"} {
		t.Run(change, func(t *testing.T) {
			_, source, _, b := c4DeletionLifecycleFixture(t)
			state := b.state
			state.Source = source.prov.Ref()
			state.Settlement = SourceInventoryFrozen
			outputs, err := b.store.ListOwnedOutputs(t.Context(), state.Source)
			require.NoError(t, err)
			require.Len(t, outputs, 1)
			state.Outputs = outputs
			id := outputs[0].ID
			switch change {
			case "receipt case":
				state.Completed = []string{strings.ToUpper(id)}
			case "duplicate output case":
				other := outputs[0]
				other.ID = strings.ToUpper(id)
				state.Outputs = append(state.Outputs, other)
			case "duplicate receipt case":
				state.Completed = []string{id, strings.ToUpper(id)}
			}
			remaining, err := sourceDeletionRemaining(state)
			if change == "receipt case" {
				require.NoError(t, err)
				require.Empty(t, remaining)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestC4DeletionLifecycleChangedOwnerCannotIssue(t *testing.T) {
	for _, change := range []string{"owner UID", "owner name"} {
		t.Run(change, func(t *testing.T) {
			a, source, ctx, b := c4DeletionLifecycleFixture(t)
			_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
			require.NoError(t, err)
			switch change {
			case "owner UID":
				source.prov.Owners[0].UID = "77777777-7777-4777-8777-777777777777"
			case "owner name":
				source.prov.Owners[0].Name = "another-owner"
			}
			require.NoError(t, source.prov.Validate())
			require.NoError(t, source.VerifySource(ctx, source.prov), "the changed chain verifies successfully")
			released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
			require.False(t, released)
			requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
			require.Empty(t, b.deleteCount)
			require.Empty(t, b.state.Completed)
			require.True(t, b.finalizer)
		})
	}
}

func TestC4DeletionLifecycleDoesNotInferEmptyFromOlderEpoch(t *testing.T) {
	a, source, ctx, b := c4DeletionLifecycleFixture(t)
	token := serveNonEnforce(t, b.store)
	_, err := b.store.WithNonEnforceConfirmation(token).ActivateEnforce(ctx)
	require.NoError(t, err)
	listed, err := b.store.ListOwnedOutputs(ctx, source.prov.Ref())
	require.NoError(t, err)
	require.Empty(t, listed)
	require.NotNil(t, entryOf(t, b.store, ownedResource).Owned, "an older-epoch owner is still stored")
	released, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
	require.False(t, released)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	require.Equal(t, SourceDeletionRevoking, b.state.Phase)
	require.Equal(t, SourceInventoryUnsettled, b.state.Settlement)
	require.True(t, b.finalizer)
}

func TestC4DeletionLifecycleDependentFirstOnRetry(t *testing.T) {
	a, source, ctx, b := c4DeletionLifecycleFixture(t)
	_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
	require.NoError(t, err)
	leaf := b.state.Outputs[0]
	environment := leaf
	environment.ResourceID = "/planes/radius/local/resourcegroups/g/providers/applications.core/environments/env"
	environment.ID = model.OwnedOutputID(environment.ResourceID)
	require.NoError(t, environment.Validate())
	b.state.Outputs = []model.OwnedOutput{environment, leaf}
	b.authorize = func(_ context.Context, output model.OwnedOutput) error {
		require.Equal(t, leaf.ID, output.ID, "environment-first inventory must not determine deletion order")
		return nil
	}
	for range 2 {
		_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source,
			&c4DeletionLifecycle{backend: b, fault: "delete", after: true})
		requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
		require.Equal(t, map[string]int{leaf.ID: 1}, b.deleteCount)
		require.Empty(t, b.state.Completed, "the lost response has no persisted receipt yet")
	}
	_, err = a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
	require.NoError(t, err)
	require.Equal(t, []string{leaf.ID}, b.state.Completed)
	require.False(t, b.deleted[environment.ID], "the environment remains while the dependent result is recovered")
}

func TestC4DeletionLifecycleRecoversResultAfterOwnerChange(t *testing.T) {
	a, source, ctx, b := c4DeletionLifecycleFixture(t)
	_, err := a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
	require.NoError(t, err)
	owner := source.prov.Owners[0]
	_, err = a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source,
		&c4DeletionLifecycle{backend: b, fault: "delete", after: true})
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	require.Empty(t, b.state.Completed)
	source.prov.Owners[0].UID = "77777777-7777-4777-8777-777777777777"
	require.Equal(t, owner, b.state.Owners[0], "marker owners cannot follow mutable live provenance")
	b.authorize = func(context.Context, model.OwnedOutput) error {
		t.Fatal("result recovery must not issue fresh deletion authority")
		return nil
	}
	c4FinishDeletion(t, a, source, ctx, b)
	require.Equal(t, []model.ObjectKey{owner}, b.state.Owners)
	require.Len(t, b.state.Completed, 1)
	require.Equal(t, 1, b.deleteCount[b.state.Completed[0]])
}

func TestC4DeletionInventoryDependencyOrder(t *testing.T) {
	_, source, _, b := c4DeletionLifecycleFixture(t)
	paths := []string{
		ownedResource,
		"/planes/radius/local/resourcegroups/g/providers/applications.core/applications/app",
		"/planes/radius/local/resourcegroups/g/providers/applications.core/environments/env",
		"/planes/radius/local/resourcegroups/g/providers/radius.core/applications/app",
		"/planes/radius/local/resourcegroups/g/providers/radius.core/environments/env",
		"/planes/radius/local/resourcegroups/g/providers/radius.core/recipepacks/pack",
		"/planes/radius/local/resourcegroups/g/providers/radius.core/otherinfra/infra",
	}
	outputs, err := b.store.ListOwnedOutputs(t.Context(), source.prov.Ref())
	require.NoError(t, err)
	state := SourceDeletionState{Source: source.prov.Ref(), Settlement: SourceInventoryFrozen}
	for _, path := range paths {
		output := outputs[0]
		output.ResourceID, output.ID = path, model.OwnedOutputID(path)
		state.Outputs = append(state.Outputs, output)
	}
	// Shuffle distinct dependency tiers without reversing equal-priority peers.
	state.Outputs = append(slices.Clone(state.Outputs[3:]), state.Outputs[:3]...)
	remaining, err := sourceDeletionRemaining(state)
	require.NoError(t, err)
	for i, path := range paths {
		require.Equal(t, path, remaining[i].ResourceID)
	}
	state.Outputs[0].ResourceID = "/not-a-resource"
	state.Outputs[0].ID = model.OwnedOutputID(state.Outputs[0].ResourceID)
	require.NoError(t, state.Outputs[0].Validate(), "inventory shape is valid but the resource cannot be ordered")
	_, err = sourceDeletionRemaining(state)
	require.Error(t, err)
}
