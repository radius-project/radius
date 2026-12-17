// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"errors"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func TestC3MappingRevisionPublication(t *testing.T) {
	for _, scenario := range []string{"higher narrowing", "lower revision", "same conflicting", "same identical", "missing entry"} {
		t.Run(scenario, func(t *testing.T) {
			h := newC3RevisionHost(t)
			f, source := h.fixture, h.source
			wide := authz.NamespaceMappings{source.prov.Namespace.Name: {
				Revision: 2, ResourceGroups: []string{authorityScope}, Environments: []string{f.bounds.Environment},
			}}
			require.NoError(t, h.publish(t, wide, f.store))
			first, err := h.issue(t)
			require.NoError(t, err)
			before, err := f.store.PolicyGeneration(t.Context())
			require.NoError(t, err)
			next := authz.NamespaceMappings{source.prov.Namespace.Name: wide[source.prov.Namespace.Name]}
			switch scenario {
			case "higher narrowing":
				next[source.prov.Namespace.Name] = authz.NamespaceMapping{Revision: 3}
			case "lower revision":
				item := next[source.prov.Namespace.Name]
				item.Revision = 1
				next[source.prov.Namespace.Name] = item
			case "same conflicting":
				next[source.prov.Namespace.Name] = authz.NamespaceMapping{Revision: 2}
			case "missing entry":
				next = nil
			}
			err = h.publish(t, next, f.store)
			switch scenario {
			case "higher narrowing":
				require.NoError(t, err)
				require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, first.ID))
			case "same identical":
				require.NoError(t, err)
				after, err := f.store.PolicyGeneration(t.Context())
				require.NoError(t, err)
				require.Equal(t, before, after, "same revision/content must not invalidate work")
			default:
				require.Error(t, err, "stale or conflicting mapping must never publish")
				after, readErr := f.store.PolicyGeneration(t.Context())
				require.NoError(t, readErr)
				require.Equal(t, before, after)
				_, err = h.issue(t)
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
				require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
			}
		})
	}
}

func seedC3MappingPublication(t *testing.T, a *ControllerAuthority, store *Store, mappings authz.NamespaceMappings, snapshot NamespacePolicySnapshot) {
	t.Helper()
	generation := currentGeneration(t, store)
	require.Equal(t, generation, snapshot.PolicyGeneration)
	state, _, err := store.ReadControllerMappingState(t.Context())
	if errors.Is(err, &database.ErrNotFound{}) {
		require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), "", ControllerMappingState{
			ID: controllerMappingStateID, TargetGeneration: generation, Namespaces: mappingDigests(mappings),
		}))
	} else {
		require.NoError(t, err)
		require.Equal(t, generation, state.TargetGeneration)
		require.Equal(t, mappingDigests(mappings), state.Namespaces)
	}
	a.publishedMappings, a.publishedPolicy = mappings, snapshot.Policy
}
