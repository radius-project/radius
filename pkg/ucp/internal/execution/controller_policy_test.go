// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestC3AdmissionUsesOnePolicySnapshot(t *testing.T) {
	h := newC3RevisionHost(t)
	require.NoError(t, h.publish(t, h.config, h.fixture.store))
	approval := h.approval(t)
	narrow := authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}}
	require.NoError(t, h.publish(t, narrow, h.fixture.store))
	broad, err := authz.NewNamespacePolicy(h.config)
	require.NoError(t, err)
	calls := 0
	h.authority.mappings = func(context.Context) (NamespacePolicySnapshot, error) {
		calls++
		if calls == 1 {
			return NamespacePolicySnapshot{Policy: broad, PolicyGeneration: h.snapshot.PolicyGeneration}, nil
		}
		return h.snapshot, nil
	}
	require.Error(t, h.authority.CheckNamespace(t.Context(), approval))
	require.Equal(t, 1, calls, "target admission and publication must use the same snapshot")
}

func TestC3AdmissionUnavailableState(t *testing.T) {
	for _, failure := range []string{"policy reader", "publication metadata"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			require.NoError(t, h.publish(t, h.config, h.fixture.store))
			record, err := h.issue(t)
			require.NoError(t, err)
			if failure == "policy reader" {
				h.authority.mappings = func(context.Context) (NamespacePolicySnapshot, error) {
					return NamespacePolicySnapshot{}, errUnavailable
				}
			} else {
				require.NoError(t, h.fixture.store.db.Delete(t.Context(), controllerMappingStateKey))
			}
			ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
			before := len(h.fixture.callbacks)
			requireAuthorityCode(t, h.authority.CheckNamespace(ctx, record.Approval), v1.CodeAuthorizationUnavailable)
			requireAuthorityCode(t, h.authority.CheckCallback(ctx, rootAnchor(t, h.fixture.store, record.ID), authorityRequest()), v1.CodeAuthorizationUnavailable)
			require.Len(t, h.fixture.callbacks, before, "unavailable policy or publication must stop callback resolution")
		})
	}
}

func TestC3InvalidReloadGatesServingAdapter(t *testing.T) {
	h := newC3RevisionHost(t)
	require.NoError(t, h.publish(t, h.config, h.fixture.store))
	_, err := h.issue(t)
	require.NoError(t, err)
	h.authority.sourceAdmission.ControlPlaneNamespace = h.source.prov.Namespace.Name
	plan, err := PlanMappingRevocation(authz.Options{}, nil, h.config)
	require.NoError(t, err)
	_, err = h.authority.RevokeMappingChanges(t.Context(), plan, h.identities(), h.fixture.store, h.install)
	require.Error(t, err)
	_, err = h.issue(t)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
}

func TestC3GenerationPublicationFailureGatesAdapterUntilRetry(t *testing.T) {
	for _, failure := range []string{"read", "advance", "publish", "wrong generation", "revoke"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			store := &c3MappingStore{Store: h.fixture.store}
			require.NoError(t, h.publish(t, h.config, store))
			first, err := h.issue(t)
			require.NoError(t, err)
			next := h.config[h.source.prov.Namespace.Name]
			next.Revision++
			plan, err := PlanMappingRevocation(authz.Options{}, h.config, authz.NamespaceMappings{h.source.prov.Namespace.Name: next})
			require.NoError(t, err)
			store.failure, store.steps = failure, nil
			run := func() error {
				_, err := h.authority.RevokeMappingChanges(t.Context(), plan, h.identities(), store,
					func(ctx context.Context, next NamespacePolicySnapshot) error {
						store.steps = append(store.steps, "publish")
						require.Equal(t, currentGeneration(t, store.Store), next.PolicyGeneration)
						if store.failure == "publish" {
							return errMappingTest
						}
						if store.failure == "wrong generation" {
							next.PolicyGeneration--
						}
						h.snapshot = next
						return nil
					})
				return err
			}
			require.Error(t, run())
			_, err = h.issue(t)
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
			requireAuthorityCode(t, h.authority.CheckNamespace(t.Context(), h.approval(t)), v1.CodeAuthorizationUnavailable)
			err = h.authority.CheckCallback(authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"}), CallbackAnchor{}, authorityRequest())
			require.ErrorAs(t, err, &denied)
			require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
			var conditions []metav1.Condition
			require.NoError(t, SetMappingRevocationCondition(&conditions, 1, authz.ModeEnforce, h.authority.mappingPublicationErr))
			require.Equal(t, "RevocationPending", conditions[0].Reason)
			switch failure {
			case "read":
				require.Equal(t, []string{"read"}, store.steps)
			case "advance":
				require.Equal(t, []string{"read", "advance"}, store.steps)
			case "publish":
				require.Equal(t, []string{"read", "advance", "publish"}, store.steps)
			}
			store.failure, store.steps = "", nil
			require.NoError(t, run())
			expected := []string{"read", "publish", "revoke"}
			if failure == "read" || failure == "advance" {
				expected = []string{"read", "advance", "publish", "revoke"}
			}
			require.Equal(t, expected, store.steps, "committed intent is not advanced twice")
			issued, err := h.issue(t)
			require.NoError(t, err)
			require.NotEqual(t, first.ID, issued.ID)
		})
	}
}

func TestC3MappingAdvanceRetriesAndExhaustion(t *testing.T) {
	for _, scenario := range []string{"first publication", "stale once", "always stale", "exhausted", "last generation"} {
		t.Run(scenario, func(t *testing.T) {
			h := newC3RevisionHost(t)
			if scenario != "first publication" {
				currentGeneration(t, h.fixture.store)
			}
			store := &c3MappingStore{Store: h.fixture.store}
			switch scenario {
			case "stale once":
				store.stale = 1
			case "always stale":
				store.stale = mappingAdvanceAttempts
			case "exhausted":
				_, err := store.Store.AdvancePolicyGeneration(t.Context(), model.MaxPolicyGeneration)
				require.NoError(t, err)
			case "last generation":
				_, err := store.Store.AdvancePolicyGeneration(t.Context(), model.MaxPolicyGeneration-1)
				require.NoError(t, err)
			}
			if scenario == "exhausted" || scenario == "last generation" {
				require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), "", ControllerMappingState{
					ID: controllerMappingStateID, TargetGeneration: currentGeneration(t, store.Store), Namespaces: map[string]PublishedNamespaceMapping{},
				}))
			}
			next, err := h.authority.commitMappingRevision(t.Context(), store, h.config, h.identities())
			switch scenario {
			case "first publication":
				require.NoError(t, err)
				require.Equal(t, uint64(1), next.TargetGeneration)
			case "stale once", "always stale":
				require.ErrorIs(t, err, ErrMappingStateUnavailable)
			case "exhausted":
				require.ErrorContains(t, err, "exhausted")
				require.Equal(t, []string{"read"}, store.steps)
			case "last generation":
				require.NoError(t, err)
				require.Equal(t, uint64(model.MaxPolicyGeneration), next.TargetGeneration)
			}
		})
	}
}

type c3MappingStore struct {
	*Store
	failure         string
	stale, failures int
	revokeCalls     int
	steps           []string
	advances        []error
}

func (s *c3MappingStore) PolicyGeneration(ctx context.Context) (uint64, error) {
	s.steps = append(s.steps, "read")
	if s.failure == "read" {
		return 0, errMappingTest
	}
	return s.Store.PolicyGeneration(ctx)
}

func (s *c3MappingStore) AdvancePolicyGenerationFrom(ctx context.Context, expected, generation uint64) (uint64, error) {
	s.steps = append(s.steps, "advance")
	if s.failure == "advance" {
		return 0, errMappingTest
	}
	if len(s.advances) != 0 {
		err := s.advances[0]
		s.advances = s.advances[1:]
		if err != nil {
			return 0, err
		}
	}
	if s.stale > 0 {
		s.stale--
		next, err := s.Store.AdvancePolicyGenerationFrom(ctx, expected, generation+1)
		if err != nil {
			return 0, err
		}
		return next, ErrStalePolicyGeneration
	}
	return s.Store.AdvancePolicyGenerationFrom(ctx, expected, generation)
}

func (s *c3MappingStore) RevokeControllerMappingBefore(ctx context.Context, cluster string, namespace model.NamespaceKey, generation uint64, predicate func(model.Approval) bool, verify func(context.Context, model.NamespaceKey) error) ([]string, error) {
	s.steps = append(s.steps, "revoke")
	s.revokeCalls++
	if s.failure == "revoke" || s.failure == "scan" || (s.failure == "namespace revoke" && namespace.Name == "other") {
		return nil, errMappingTest
	}

	return s.Store.RevokeControllerMappingBefore(ctx, cluster, namespace, generation, predicate, verify)
}

func (s *c3MappingStore) mappingNamespaces(ctx context.Context, cluster string) ([]string, error) {
	names, err := s.Store.mappingNamespaces(ctx, cluster)
	if s.failure == "enumeration" {
		return names, errors.Join(err, errMappingTest)
	}
	return names, err
}

func (s *c3MappingStore) CompareAndSwapControllerMappingState(ctx context.Context, etag string, state ControllerMappingState) error {
	if s.failure == "state CAS" {
		return errMappingTest
	}
	if s.failures > 0 {
		s.failures--
		return &database.ErrConcurrency{}
	}
	return s.Store.CompareAndSwapControllerMappingState(ctx, etag, state)
}

func (s *c3MappingStore) ReadControllerMappingState(ctx context.Context) (ControllerMappingState, string, error) {
	if s.failure == "state read" {
		return ControllerMappingState{}, "", errMappingTest
	}
	return s.Store.ReadControllerMappingState(ctx)
}

func (s *c3MappingStore) recoverControllerMappingBefore(ctx context.Context, cluster string, namespace model.NamespaceKey, generation uint64) ([]string, error) {
	if s.failure == "recovery" {
		return nil, errMappingTest
	}
	return s.Store.recoverControllerMappingBefore(ctx, cluster, namespace, generation)
}

func TestC3MappingCommitRecoveryFailures(t *testing.T) {
	for _, pending := range []bool{false, true} {
		for _, failure := range []string{"state read", "state CAS", "advance", "stale advance", "recovery", "missing identity", "no scanner"} {
			t.Run(fmt.Sprintf("pending=%t/%s", pending, failure), func(t *testing.T) {
				h := newC3RevisionHost(t)
				s := &c3MappingStore{Store: h.fixture.store}
				require.NoError(t, h.publish(t, h.config, s))
				createSource(t, s.Store, h.approval(t))
				mapping := h.config[h.source.prov.Namespace.Name]
				mapping.Revision++
				h.config[h.source.prov.Namespace.Name] = mapping
				if pending {
					_, etag, err := s.ReadControllerMappingState(t.Context())
					require.NoError(t, err)
					require.NoError(t, s.CompareAndSwapControllerMappingState(t.Context(), etag, ControllerMappingState{
						ID: controllerMappingStateID, TargetGeneration: currentGeneration(t, s.Store) + 1, Namespaces: mappingDigests(h.config),
					}))
				}
				identities := h.identities()
				s.failure = failure
				switch failure {
				case "stale advance":
					s.advances = []error{ErrStalePolicyGeneration}
				case "missing identity":
					identities = nil
				case "no scanner":
					h.authority.authority.options.Store = &authorityStoreProbe{recordStore: s.Store}
				}
				_, err := h.authority.commitMappingRevision(t.Context(), s, h.config, identities)
				if failure == "stale advance" || (!pending && (failure == "recovery" || failure == "missing identity" || failure == "no scanner")) || (pending && failure == "state CAS") {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}
