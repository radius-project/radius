// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestC3MappingDiff(t *testing.T) {
	environment := authorityScope + "/providers/Radius.Core/environments/dev"
	original := authz.NamespaceMappings{
		"removed": {Revision: 1, ResourceGroups: []string{authorityScope}},
		"narrowed": {Revision: 1, ResourceGroups: []string{authorityScope, strings.ToUpper(authorityScope)},
			Environments: []string{environment}},
		"retained": {Revision: 1, ResourceGroups: []string{authorityScope}},
	}
	replacement := authz.NamespaceMappings{
		"narrowed": {Revision: 1, ResourceGroups: []string{strings.ToUpper(authorityScope)}},
		"retained": {Revision: 1, ResourceGroups: []string{strings.ToUpper(authorityScope)}, Environments: []string{environment}},
		"added":    {Revision: 1, ResourceGroups: []string{authorityScope}},
	}
	plan, err := PlanMappingRevocation(authz.Options{}, original, replacement)
	require.NoError(t, err)
	require.Equal(t, []NamespaceMappingChange{
		{Namespace: "narrowed", Environments: []string{strings.ToLower(environment)}},
		{Namespace: "removed", Removed: true, ResourceGroups: []string{strings.ToLower(authorityScope)}},
	}, plan.Changes())
	changes := plan.Changes()
	changes[0].Environments[0] = "modified"
	delete(original, "removed")
	delete(replacement, "narrowed")
	require.Equal(t, strings.ToLower(environment), plan.Changes()[0].Environments[0], "plan must own its input")
	require.Len(t, plan.Changes(), 2)
	for _, invalidBefore := range []bool{false, true} {
		before, after := authz.NamespaceMappings{}, authz.NamespaceMappings{"team-a": {Revision: 1, ResourceGroups: []string{"not-a-scope"}}}
		if invalidBefore {
			before, after = after, before
		}
		_, err := PlanMappingRevocation(authz.Options{}, before, after)
		require.Error(t, err)
	}
	empty, err := PlanMappingRevocation(authz.Options{}, nil, authz.NamespaceMappings{"added": {Revision: 1, ResourceGroups: []string{authorityScope}}})
	require.NoError(t, err)
	require.Empty(t, empty.Changes())
}

func TestC3MappingReloadRejectsCustomControlPlane(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			_, core := newAuthorityFixture(t)
			core.options.ComponentMode = mode
			core.options.Controller = &ControllerSources{Component: adapterControllerComponent, ClusterID: sourceCluster}
			plan, err := PlanMappingRevocation(authz.Options{}, nil, authz.NamespaceMappings{
				"radius-custom": {Revision: 1, ResourceGroups: []string{authorityScope}},
			})
			require.NoError(t, err, "a plan built for another installation needs revalidation")
			a := &ControllerAuthority{authority: core, sourceAdmission: authz.Options{
				Mode: authz.ModeEnforce, ControlPlaneNamespace: "radius-custom", TargetClusterIsDistinct: true,
			}}
			published := false
			_, err = a.RevokeMappingChanges(t.Context(), plan, nil, nil,
				func(context.Context, NamespacePolicySnapshot) error { published = true; return nil })
			require.ErrorContains(t, err, "control-plane source namespace")
			require.False(t, published)
		})
	}
}

func TestC3MappingPlanUsesSourceOptions(t *testing.T) {
	for _, namespace := range []string{"radius-system", "radius-custom", "team-a"} {
		for _, previous := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/previous=%t", namespace, previous), func(t *testing.T) {
				mapping := authz.NamespaceMappings{namespace: {Revision: 1, ResourceGroups: []string{authorityScope}}}
				var before, after authz.NamespaceMappings
				if previous {
					before = mapping
				} else {
					after = mapping
				}
				_, err := PlanMappingRevocation(authz.Options{
					ControlPlaneNamespace: "radius-custom", TargetClusterIsDistinct: true,
				}, before, after)
				if namespace == "team-a" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "control-plane source namespace")
				}
			})
		}
	}
}

func TestC3MappingExecutorRetriesAndRecovery(t *testing.T) {
	for _, failure := range []string{"none", "scan", "publish", "wrong snapshot", "namespace"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, prov := h.fixture, h.source.prov
			require.NoError(t, h.publish(t, h.config, f.store))
			plan, err := PlanMappingRevocation(authz.Options{}, h.config, authz.NamespaceMappings{prov.Namespace.Name: {Revision: 2}})
			require.NoError(t, err)
			authority := func() *ControllerAuthority {
				a := newRevisionReplica(t, h)
				a.authority.mappings = h.authority.mappings
				return a.authority
			}
			approval := h.approval(t)
			first := createSource(t, f.store, approval)
			other := approval
			otherProv := withSource(prov, "other", "77777777-7777-4777-8777-777777777777")
			other.Provenance = &otherProv
			second := createSource(t, f.store, other)
			cleanup := createSource(t, f.store, deleteOnlyApproval(prov))
			store := &c3MappingStore{Store: f.store, failure: failure}
			namespace := map[string]model.NamespaceKey{prov.Namespace.Name: prov.Namespace}
			if failure == "namespace" {
				delete(namespace, prov.Namespace.Name)
			}
			publish := func(_ context.Context, policy NamespacePolicySnapshot) error {
				if store.failure == "publish" {
					return errMappingTest
				}
				if store.failure != "wrong snapshot" {
					h.snapshot = policy
				}
				return nil
			}
			ids, err := authority().RevokeMappingChanges(t.Context(), plan, namespace, store, publish)
			if failure == "none" {
				require.NoError(t, err)
				require.ElementsMatch(t, []string{first.ID, second.ID}, ids)
			} else {
				require.Error(t, err, "failed attempts never report success")
				if failure != "wrong snapshot" && failure != "namespace" {
					require.ErrorIs(t, err, errMappingTest)
				}
			}
			require.Equal(t, model.RecordActive, recordStatus(t, f.store, cleanup.ID), "mapping removal preserves delete-only work")
			if failure == "publish" || failure == "namespace" || failure == "wrong snapshot" {
				require.Zero(t, store.revokeCalls)
				require.Equal(t, model.RecordActive, recordStatus(t, f.store, first.ID))
			}
			store.failure = ""
			namespace[prov.Namespace.Name] = prov.Namespace
			// A fresh adapter has no in-memory retry queue. The host replays the
			// same retained plan and canonical revocation recovers terminal roots.
			_, err = authority().RevokeMappingChanges(t.Context(), plan, namespace, store, publish)
			require.NoError(t, err)
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, first.ID))
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, second.ID))
			calls := store.revokeCalls
			ids, err = authority().RevokeMappingChanges(t.Context(), plan, namespace, store, publish)
			require.NoError(t, err)
			require.Empty(t, ids, "repeat must be idempotent")
			require.Greater(t, store.revokeCalls, calls, "terminal roots still require recovery on replay")
		})
	}
}

func TestC3MappingRestartCompletesTerminalCascade(t *testing.T) {
	for _, readmitted := range []bool{false, true} {
		t.Run(fmt.Sprintf("readmitted=%t", readmitted), func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, prov := h.fixture, h.source.prov
			require.NoError(t, h.publish(t, h.config, f.store))
			write := claimWrite(t, f.store, h.approval(t), ownedWrite, ownedResource)
			queued := queueAs(t, f.store, write.record.ID, adapterControllerComponent)
			childBounds := write.record.Approval
			childBounds.ParentRecordID = write.record.ID
			child, childETag, err := f.store.CreateNestedRecord(t.Context(), write.record.ID,
				etagOf(t, f.store, write.record.ID), childBounds, time.Time{})
			require.NoError(t, err)
			childWrite := claimOn(t, f.store, child, childETag, ownedWrite, ownedResource)
			other := withSource(prov, "unrelated", "77777777-7777-4777-8777-777777777777")
			other.Namespace = model.NamespaceKey{Name: "other", UID: ownerUID}
			other.Source.Namespace, other.Owners = "other", nil
			unrelated := claimWrite(t, f.store, sourceApproval(other), ownedWrite, ownedResource)
			// Model an interrupted cascade, then replay after restoring scopes.
			endDirectly(t, f.store, unrelated.record.ID, model.RecordRevoked)
			endDirectly(t, f.store, write.record.ID, model.RecordRevoked)
			replacement := authz.NamespaceMappings{prov.Namespace.Name: {Revision: 2}}
			if readmitted {
				replacement = h.config
			}
			plan, err := PlanMappingRevocation(authz.Options{}, nil, replacement)
			require.NoError(t, err)
			db := f.store.db
			f.store.db = &revocationFailureDB{Client: db, operations: []string{write.envelope.OperationID}}
			_, err = h.authority.RevokeMappingChanges(t.Context(), plan, h.identities(), f.store, h.install)
			require.ErrorContains(t, err, `verified namespace identity required for "other"`)
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, child.ID))
			require.Equal(t, model.OperationRunning, stored(t, f.store, write.envelope).Operation.Status)
			require.Equal(t, model.OperationRunning, stored(t, f.store, unrelated.envelope).Operation.Status,
				"recovery must remain scoped to verified namespaces")
			f.store.db = db
			replica := newRevisionReplica(t, h)
			require.Error(t, replica.authority.AdoptControllerMappings(t.Context(), replacement, h.identities(), replica.install))
			for _, operation := range []model.Envelope{write.envelope, childWrite.envelope, queued} {
				require.Equal(t, model.OperationCancelled, stored(t, f.store, operation).Operation.Status)
			}
			require.Equal(t, model.OperationRunning, stored(t, f.store, unrelated.envelope).Operation.Status,
				"adoption must not bypass missing namespace proof")
		})
	}
}

func TestC3MappingNarrowingRetainsAllowedWork(t *testing.T) {
	for _, narrowing := range []string{"group", "environment"} {
		t.Run(narrowing, func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, prov, a := h.fixture, h.source.prov, h.authority
			otherGroup := "/planes/radius/local/resourceGroups/other"
			otherEnvironment := otherGroup + "/providers/Radius.Core/environments/env"
			before := authz.NamespaceMappings{prov.Namespace.Name: {Revision: 1,
				ResourceGroups: []string{authorityScope, otherGroup},
				Environments:   []string{f.bounds.Environment, otherEnvironment},
			}}
			replacement := authz.NamespaceMapping{
				Revision:       2,
				ResourceGroups: []string{authorityScope, otherGroup},
				Environments:   []string{f.bounds.Environment, otherEnvironment},
			}
			if narrowing == "group" {
				replacement.ResourceGroups = []string{otherGroup}
			} else {
				replacement.Environments = []string{otherEnvironment}
			}
			plan, err := PlanMappingRevocation(authz.Options{}, before, authz.NamespaceMappings{prov.Namespace.Name: replacement})
			require.NoError(t, err)
			require.NoError(t, h.publish(t, before, f.store))
			a.sources = &mappingSourceFixture{controllerSourceFixture: h.source, scopes: map[string]string{
				"77777777-7777-4777-8777-777777777777": otherGroup,
			}}
			approval := h.approval(t)
			affected := createSource(t, f.store, approval)
			approval.Application = otherGroup + "/providers/Radius.Core/applications/app"
			retainedSource := withSource(prov, "retained", "77777777-7777-4777-8777-777777777777")
			approval.Provenance = &retainedSource
			approval.Environment = otherEnvironment
			approval.Targets = []string{approval.Application}
			approval.Bounds = []model.ActionTarget{{Action: approval.Actions[0], Target: approval.Application}}
			approval.Routes = append([]model.ActionTarget(nil), approval.Bounds...)
			retained := createSource(t, f.store, approval)
			ids, err := a.RevokeMappingChanges(t.Context(), plan, h.identities(), f.store, h.install)
			require.NoError(t, err)
			require.Equal(t, []string{affected.ID}, ids)
			require.Equal(t, model.RecordActive, recordStatus(t, f.store, retained.ID))
			require.ErrorIs(t, f.store.checkPolicyGeneration(t.Context(), retained), ErrStalePolicyGeneration,
				"global generation advancement also makes retained active records ineffective")
		})
	}
}

func TestC3MappingRevalidatesWithoutTrustedBefore(t *testing.T) {
	for _, scenario := range []string{"startup", "dishonest before", "restart after failure", "unverified namespace"} {
		t.Run(scenario, func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, prov, approval := h.fixture, h.source.prov, h.approval(t)
			require.NoError(t, h.publish(t, h.config, f.store))
			record := createSource(t, f.store, approval)
			identities := h.identities()
			newAdapter := func() *ControllerAuthority {
				replica := newRevisionReplica(t, h)
				replica.authority.mappings = h.authority.mappings
				return replica.authority
			}
			a := newAdapter()
			store := &c3MappingStore{Store: f.store}
			publish := h.install
			if scenario == "dishonest before" {
				wide, err := PlanMappingRevocation(authz.Options{}, nil, authz.NamespaceMappings{prov.Namespace.Name: {Revision: 1,
					ResourceGroups: []string{authorityScope}, Environments: []string{f.bounds.Environment},
				}})
				require.NoError(t, err)
				_, err = a.RevokeMappingChanges(t.Context(), wide, identities, store, publish)
				require.NoError(t, err)
				require.Equal(t, model.RecordActive, recordStatus(t, f.store, record.ID))
			}
			if scenario == "unverified namespace" {
				other := approval
				otherProv := withSource(prov, "other", "77777777-7777-4777-8777-777777777777")
				otherProv.Namespace = model.NamespaceKey{Name: "other", UID: ownerUID}
				otherProv.Source.Namespace, otherProv.Owners = "other", nil
				other.Provenance = &otherProv
				createSource(t, f.store, other)
			}
			// A restarted host only knows its new configuration. A supplied
			// empty diff must not hide pre-existing, now unauthorized records.
			plan, err := PlanMappingRevocation(authz.Options{}, nil, authz.NamespaceMappings{prov.Namespace.Name: {Revision: 2}})
			require.NoError(t, err)
			if scenario == "restart after failure" {
				store.failure = "scan"
				_, err = a.RevokeMappingChanges(t.Context(), plan, identities, store, publish)
				require.ErrorIs(t, err, errMappingTest)
				a, store.failure = newAdapter(), ""
			}
			ids, err := a.RevokeMappingChanges(t.Context(), plan, identities, store, publish)
			if scenario == "unverified namespace" {
				require.ErrorContains(t, err, "other")
				require.NotContains(t, err.Error(), prov.Namespace.Name)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, []string{record.ID}, ids)
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, record.ID))
		})
	}
}

func TestC3MappingVerifiedNamespacesProgress(t *testing.T) {
	for _, invalid := range []string{"missing", "name mismatch", "invalid UID"} {
		t.Run(invalid, func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, prov, a := h.fixture, h.source.prov, h.authority
			require.NoError(t, h.publish(t, h.config, f.store))
			createSource(t, f.store, sourceApproval(prov))
			other := withSource(prov, "other", "77777777-7777-4777-8777-777777777777")
			other.Namespace = model.NamespaceKey{Name: "missing", UID: ownerUID}
			other.Source.Namespace, other.Owners = "missing", nil
			createSource(t, f.store, sourceApproval(other))
			plan, err := PlanMappingRevocation(authz.Options{}, authz.NamespaceMappings{
				"missing": {Revision: 1}, prov.Namespace.Name: {Revision: 1},
			}, authz.NamespaceMappings{prov.Namespace.Name: {Revision: 2}})
			require.NoError(t, err)
			store := &c3MappingStore{Store: f.store}
			identities := h.identities()
			switch invalid {
			case "name mismatch":
				identities["missing"] = prov.Namespace
			case "invalid UID":
				identities["missing"] = model.NamespaceKey{Name: "missing", UID: "not-a-uid"}
			}
			_, err = a.RevokeMappingChanges(t.Context(), plan, identities, store, h.install)
			require.ErrorContains(t, err, "missing")
			require.Positive(t, store.revokeCalls, "an unverified namespace must not block verified namespaces")
			_, err = a.RevokeMappingChanges(t.Context(), plan, map[string]model.NamespaceKey{
				prov.Namespace.Name: prov.Namespace, "missing": other.Namespace,
			}, store, h.install)
			require.NoError(t, err, "retry with the missing identity completes")
		})
	}
}

func TestC3MappingPartialStoreErrors(t *testing.T) {
	for _, failure := range []string{"enumeration", "namespace revoke"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, prov, a := h.fixture, h.source.prov, h.authority
			require.NoError(t, h.publish(t, h.config, f.store))
			first := createSource(t, f.store, sourceApproval(prov))
			other := withSource(prov, "other", "77777777-7777-4777-8777-777777777777")
			other.Namespace = model.NamespaceKey{Name: "other", UID: ownerUID}
			other.Source.Namespace, other.Owners = "other", nil
			second := createSource(t, f.store, sourceApproval(other))
			store := &c3MappingStore{Store: f.store, failure: failure}
			a.authority.options.Store = store
			plan, err := PlanMappingRevocation(authz.Options{}, nil, authz.NamespaceMappings{prov.Namespace.Name: {Revision: 2}})
			require.NoError(t, err)
			identities := map[string]model.NamespaceKey{prov.Namespace.Name: prov.Namespace, "other": other.Namespace}
			_, err = a.RevokeMappingChanges(t.Context(), plan, identities, store, h.install)
			require.ErrorIs(t, err, errMappingTest)
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, first.ID))
			if failure == "namespace revoke" {
				require.Equal(t, model.RecordActive, recordStatus(t, f.store, second.ID))
			} else {
				require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, second.ID))
			}
			store.failure = ""
			_, err = a.RevokeMappingChanges(t.Context(), plan, identities, store, h.install)
			require.NoError(t, err)
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, second.ID))
		})
	}
}

func TestC3MappingUsesLastPublishedSnapshot(t *testing.T) {
	h := newC3RevisionHost(t)
	require.NoError(t, h.publish(t, h.config, h.fixture.store))
	// No record remains to rediscover this namespace. The adapter's own
	// publication history must still drive the narrowing identity check.
	empty, err := PlanMappingRevocation(authz.Options{}, nil, nil)
	require.NoError(t, err)
	_, err = h.authority.RevokeMappingChanges(t.Context(), empty, nil, h.fixture.store, h.install)
	require.ErrorContains(t, err, h.source.prov.Namespace.Name)
}

func TestC3MappingStaleReplicaDeniedAfterPublication(t *testing.T) {
	h := newC3RevisionHost(t)
	store := h.fixture.store
	require.NoError(t, h.publish(t, h.config, store))
	replica := newRevisionReplica(t, h)
	require.NoError(t, replica.authority.AdoptControllerMappings(t.Context(), h.config, replica.identities(), replica.install))
	first, err := replica.issue(t)
	require.NoError(t, err)
	require.NoError(t, h.publish(t, authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}}, store))
	require.Equal(t, model.RecordRevoked, recordStatus(t, store, first.ID))
	late, err := replica.issue(t)
	require.Nil(t, late)
	require.ErrorIs(t, err, ErrMappingRevisionStale)
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
	// Even a replica with no prior record cannot issue with its old snapshot.
	newReplica := newRevisionReplica(t, h)
	newReplica.snapshot = replica.snapshot
	_, err = newReplica.issue(t)
	require.ErrorIs(t, err, ErrMappingRevisionStale)
	replica.snapshot = h.snapshot
	_, err = replica.issue(t)
	require.Error(t, err, "a fresh shared policy denies the same request")
}

func TestC3MappingConcurrentPublishersHaveOneCASWinner(t *testing.T) {
	h := newC3RevisionHost(t)
	f, source, wide := h.fixture, h.source, h.config
	require.NoError(t, h.publish(t, wide, f.store))
	snapshots := [2]NamespacePolicySnapshot{h.snapshot, h.snapshot}
	var adapters [2]*ControllerAuthority
	for i := range adapters {
		var err error
		adapters[i], err = NewControllerAuthority(h.authority.authority.options, source,
			func(context.Context) (NamespacePolicySnapshot, error) { return snapshots[i], nil }, authz.Options{})
		require.NoError(t, err)
		seedC3MappingPublication(t, adapters[i], f.store, wide, snapshots[i])
	}
	release := make(chan struct{})
	read := make(chan struct{}, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type publicationResult struct {
		index int
		err   error
	}
	results := make(chan publicationResult, 2)
	sameContent := authz.NamespaceMappings{source.prov.Namespace.Name: {
		Revision: 2, ResourceGroups: []string{authorityScope}, Environments: []string{f.bounds.Environment},
	}}
	for i, replacement := range []authz.NamespaceMappings{sameContent, {source.prov.Namespace.Name: {Revision: 2}}} {
		plan, err := PlanMappingRevocation(authz.Options{}, wide, replacement)
		require.NoError(t, err)
		store := &c3GenerationReadBarrier{Store: f.store, read: read, release: release}
		go func() {
			_, err := adapters[i].RevokeMappingChanges(ctx, plan, map[string]model.NamespaceKey{source.prov.Namespace.Name: source.prov.Namespace}, store,
				func(_ context.Context, next NamespacePolicySnapshot) error { snapshots[i] = next; return nil })
			results <- publicationResult{index: i, err: err}
		}()
	}
	for range adapters {
		select {
		case <-read:
		case <-ctx.Done():
			t.Fatal("publishers did not reach the shared generation read")
		}
	}
	close(release)
	winner, loser := -1, -1
	for range adapters {
		select {
		case result := <-results:
			if result.err == nil {
				require.Equal(t, -1, winner, "only one publisher can win CAS from the same generation")
				winner = result.index
			} else {
				require.ErrorIs(t, result.err, errMappingTest, "the loser fails closed when its retry read is unavailable")
				loser = result.index
			}
		case <-ctx.Done():
			t.Fatal("publishers did not complete")
		}
	}
	require.NotEqual(t, -1, winner)
	require.NotEqual(t, -1, loser)
	require.Equal(t, uint64(2), snapshots[winner].PolicyGeneration)
	require.Equal(t, uint64(1), snapshots[loser].PolicyGeneration, "a lost CAS must never publish")
	identity := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
	_, err := adapters[loser].IssueSource(identity, authorityRequest(), source.prov.Source)
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code, "the failed publisher is locally gated")
	stale := snapshots[loser]
	replica, err := NewControllerAuthority(h.authority.authority.options, source,
		func(context.Context) (NamespacePolicySnapshot, error) { return stale, nil }, authz.Options{})
	require.NoError(t, err)
	_, err = replica.IssueSource(identity, authorityRequest(), source.prov.Source)
	require.ErrorIs(t, err, ErrMappingRevisionStale, "even a new replica cannot issue with the loser's snapshot")
	require.ErrorAs(t, err, &denied)
	require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
}

type c3GenerationReadBarrier struct {
	*Store
	read     chan struct{}
	release  <-chan struct{}
	readOnce bool
}

func (s *c3GenerationReadBarrier) ReadControllerMappingState(ctx context.Context) (ControllerMappingState, string, error) {
	if s.readOnce {
		// Make the losing publisher's bounded reread fail after the real CAS
		// race, keeping its original snapshot available for the denial check.
		return ControllerMappingState{}, "", errMappingTest
	}
	s.readOnce = true
	state, etag, err := s.Store.ReadControllerMappingState(ctx)
	if err != nil {
		return ControllerMappingState{}, "", err
	}
	s.read <- struct{}{}
	select {
	case <-s.release:
		return state, etag, nil
	case <-ctx.Done():
		return ControllerMappingState{}, "", ctx.Err()
	}
}

func TestC3MappingPredicateUnavailableIsNotSuccess(t *testing.T) {
	for _, failure := range []string{"mutable snapshot", "live inputs"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, a := h.fixture, h.authority
			require.NoError(t, h.publish(t, h.config, f.store))
			plan, err := PlanMappingRevocation(authz.Options{}, h.config, authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}})
			require.NoError(t, err)
			record := createSource(t, f.store, h.approval(t))
			reads := 0
			a.mappings = func(context.Context) (NamespacePolicySnapshot, error) {
				reads++
				if reads > 1 {
					return NamespacePolicySnapshot{}, errMappingTest
				}
				return h.snapshot, nil
			}
			if failure == "live inputs" {
				h.source.inputErr = errMappingTest
			}
			ids, err := a.RevokeMappingChanges(t.Context(), plan, h.identities(), f.store, h.install)
			if failure == "mutable snapshot" {
				require.NoError(t, err, "cleanup pins the validated replacement instead of reloading mutable local policy")
			} else {
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			}
			require.Equal(t, []string{record.ID}, ids, "unavailable current policy revokes conservatively")
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, record.ID))
		})
	}
}

type mappingBlockingSource struct {
	*controllerSourceFixture
	entered chan struct{}
	release chan struct{}
}

func (s *mappingBlockingSource) CaptureSource(ctx context.Context, key model.ObjectKey) (model.Provenance, error) {
	close(s.entered)
	<-s.release
	return s.controllerSourceFixture.CaptureSource(ctx, key)
}

func TestC3MappingFenceOrdersAdapterIssuance(t *testing.T) {
	t.Run("same adapter", func(t *testing.T) {
		h := newC3RevisionHost(t)
		f, a := h.fixture, h.authority
		require.NoError(t, h.publish(t, h.config, f.store))
		source := &mappingBlockingSource{
			controllerSourceFixture: h.source,
			entered:                 make(chan struct{}), release: make(chan struct{}),
		}
		a.sources = source
		t.Cleanup(func() {
			select {
			case <-source.release:
			default:
				close(source.release)
			}
		})
		plan, err := PlanMappingRevocation(authz.Options{}, h.config, authz.NamespaceMappings{source.prov.Namespace.Name: {Revision: 2}})
		require.NoError(t, err)
		ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
		issued := make(chan *model.Record, 1)
		issueErr := make(chan error, 1)
		go func() {
			record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			issued <- record
			issueErr <- err
		}()
		<-source.entered
		published := make(chan struct{})
		revoking := make(chan struct{})
		revokeErr := make(chan error, 1)
		go func() {
			close(revoking)
			_, err := a.RevokeMappingChanges(t.Context(), plan, h.identities(), f.store,
				func(ctx context.Context, p NamespacePolicySnapshot) error { close(published); return h.install(ctx, p) })
			revokeErr <- err
		}()
		<-revoking
		select {
		case <-published:
			t.Fatal("publication must wait for this adapter's in-flight issuance")
		case <-time.After(50 * time.Millisecond):
		}
		close(source.release)
		require.NoError(t, <-issueErr)
		record := <-issued
		require.NotNil(t, record)
		require.NoError(t, <-revokeErr)
		select {
		case <-published:
		default:
			t.Fatal("replacement policy was not published")
		}
		require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, record.ID))
	})
}

type mappingSourceFixture struct {
	*controllerSourceFixture
	scopes map[string]string
}

func (s *mappingSourceFixture) LoadDeploymentInputs(ctx context.Context, prov model.Provenance) (kubeauthz.DeploymentInputs, error) {
	if scope, ok := s.scopes[prov.Source.UID]; ok {
		config := sdkclients.ProviderConfig{
			Deployments: &sdkclients.Deployments{Type: sdkclients.ProviderTypeDeployments, Value: sdkclients.Value{Scope: scope}},
			Radius:      &sdkclients.Radius{Type: sdkclients.ProviderTypeRadius, Value: sdkclients.Value{Scope: scope}},
		}
		return kubeauthz.DeploymentInputs{
			Scope: scope, Deployment: sdkclients.Deployment{Properties: &sdkclients.DeploymentProperties{ProviderConfig: config}},
		}, nil
	}
	return s.controllerSourceFixture.LoadDeploymentInputs(ctx, prov)
}

var errMappingTest = errors.New("mapping recovery unavailable")

func TestC3MappingModesAndConditions(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce, "unknown"} {
		t.Run(string(mode), func(t *testing.T) {
			_, core := newAuthorityFixture(t)
			core.options.ComponentMode = mode
			a := &ControllerAuthority{authority: core}
			plan, err := PlanMappingRevocation(authz.Options{}, authz.NamespaceMappings{"team-a": {Revision: 1}}, nil)
			require.NoError(t, err)
			var logs []string
			logger := funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{})
			_, err = a.RevokeMappingChanges(logr.NewContext(t.Context(), logger), plan, nil, nil, nil)
			if mode == authz.ModeOff || mode == authz.ModeDryRun {
				require.NoError(t, err, "bypass must not call publisher or store")
				if mode == authz.ModeDryRun {
					require.Contains(t, strings.Join(logs, "\n"), "would revoke")
					require.Contains(t, strings.Join(logs, "\n"), "team-a")
				} else {
					require.Empty(t, logs)
				}
			} else {
				require.Error(t, err)
			}
			var conditions []metav1.Condition
			conditionErr := SetMappingRevocationCondition(&conditions, 3, mode, err)
			if mode == "unknown" {
				require.Error(t, conditionErr)
				require.Empty(t, conditions)
				return
			}
			require.NoError(t, conditionErr)
			if mode == authz.ModeOff {
				require.Empty(t, conditions)
				return
			}
			require.Equal(t, metav1.ConditionFalse, conditions[0].Status)
			reason := "RevocationPending"
			if mode == authz.ModeDryRun {
				reason = "WouldRevoke"
			}
			require.Equal(t, reason, conditions[0].Reason)
			require.EqualValues(t, 3, conditions[0].ObservedGeneration)
		})
	}
	var conditions []metav1.Condition
	require.NoError(t, SetMappingRevocationCondition(&conditions, 4, authz.ModeEnforce, nil))
	require.Equal(t, "MappingRevoked", conditions[0].Reason)
	require.Equal(t, metav1.ConditionTrue, conditions[0].Status)
}
