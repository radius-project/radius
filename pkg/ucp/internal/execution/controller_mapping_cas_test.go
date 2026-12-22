// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"math"
	"strconv"
	"testing"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func TestC3MappingStateCASRetries(t *testing.T) {
	for _, failures := range []int{1, mappingAdvanceAttempts} {
		t.Run(strconv.Itoa(failures), func(t *testing.T) {
			h := newC3RevisionHost(t)
			store := &c3MappingStore{Store: h.fixture.store, failures: failures}
			err := h.publish(t, h.config, store)
			if failures == mappingAdvanceAttempts {
				require.ErrorIs(t, err, ErrMappingStateUnavailable)
				_, _, err := store.ReadControllerMappingState(t.Context())
				require.ErrorIs(t, err, &database.ErrNotFound{})
			} else {
				require.NoError(t, err)
				state, err := store.ReadPublishedControllerMappings(t.Context())
				require.NoError(t, err)
				require.Equal(t, uint64(1), state.TargetGeneration)
			}
		})
	}
}

func TestC3MappingRevisionPreservesInt64Precision(t *testing.T) {
	h := newC3RevisionHost(t)
	mapping := h.config[h.source.prov.Namespace.Name]
	mapping.Revision = math.MaxInt64
	h.config[h.source.prov.Namespace.Name] = mapping
	require.NoError(t, h.publish(t, h.config, h.fixture.store))
	state, err := h.fixture.store.ReadPublishedControllerMappings(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), state.Namespaces[h.source.prov.Namespace.Name].Revision)
	replica := newRevisionReplica(t, h)
	require.NoError(t, replica.authority.AdoptControllerMappings(t.Context(), h.config, replica.identities(), replica.install))
}

func TestC3MappingRecoveryDoesNotRevokeCurrentOrDeleteOnlyOnUIDReplacement(t *testing.T) {
	h := newC3RevisionHost(t)
	store := h.fixture.store
	require.NoError(t, h.publish(t, h.config, store))
	record, err := h.issue(t)
	require.NoError(t, err)
	cleanup := createSource(t, store, deleteOnlyApproval(h.source.prov))
	replacement := h.source.prov.Namespace
	replacement.UID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	ended, err := store.recoverControllerMappingBefore(t.Context(), sourceCluster, replacement, record.PolicyGeneration)
	require.NoError(t, err)
	require.Empty(t, ended)
	require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID))
	require.Equal(t, model.RecordActive, recordStatus(t, store, cleanup.ID))
	// With current mapping proof, ordinary namespace identity revocation
	// retains B's behavior, including the delete-only identity boundary.
	for _, proof := range []string{"missing", "unavailable", "verified"} {
		var verify func(context.Context, model.NamespaceKey) error
		if proof != "missing" {
			verify = func(_ context.Context, namespace model.NamespaceKey) error {
				require.Equal(t, replacement, namespace)
				if proof == "unavailable" {
					return errMappingTest
				}
				return nil
			}
		}
		ended, err = store.RevokeControllerMappingBefore(t.Context(), sourceCluster, replacement, record.PolicyGeneration, func(model.Approval) bool { return true }, verify)
		if proof == "verified" {
			require.NoError(t, err)
			require.ElementsMatch(t, []string{record.ID, cleanup.ID}, ended)
		} else {
			require.Error(t, err)
			require.Empty(t, ended)
			require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID))
			require.Equal(t, model.RecordActive, recordStatus(t, store, cleanup.ID))
		}
	}
}
