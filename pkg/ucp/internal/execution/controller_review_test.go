// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

func TestC3DelayedNamespaceScanPreservesReplacement(t *testing.T) {
	h := newC3RevisionHost(t)
	store := h.fixture.store
	require.NoError(t, h.publish(t, h.config, store))
	old := h.source.prov.Namespace
	retired, err := h.issue(t)
	require.NoError(t, err)
	replica := newRevisionReplica(t, h)
	replacement := &controllerSourceFixture{prov: h.source.prov}
	replacement.prov.Namespace.UID = ownerUID
	replica.source = replacement
	replica.authority.sources = replica.source
	h.authority.VerifyNamespace = func(_ context.Context, observed model.NamespaceKey) error {
		if observed != replica.source.prov.Namespace {
			return model.ErrSourceChanged
		}
		return nil
	}
	replica.authority.VerifyNamespace = h.authority.VerifyNamespace
	var current *model.Record
	var operation model.Envelope
	plan, err := PlanMappingRevocation(authz.Options{}, nil, h.config)
	require.NoError(t, err)
	_, err = h.authority.RevokeMappingChanges(t.Context(), plan, map[string]model.NamespaceKey{old.Name: old}, store,
		func(ctx context.Context, snapshot NamespacePolicySnapshot) error {
			require.NoError(t, h.install(ctx, snapshot))
			require.NoError(t, replica.publish(t, replica.config, store))
			var err error
			current, err = replica.issue(t)
			require.NoError(t, err)
			operation = queueAs(t, store, current.ID, adapterControllerComponent)
			return nil
		})
	require.ErrorIs(t, err, model.ErrSourceChanged, "a delayed identity is unavailable, not proof the current UID is retired")
	require.Equal(t, model.RecordActive, recordStatus(t, store, current.ID))
	require.Equal(t, model.OperationQueued, stored(t, store, operation).Operation.Status)
	require.NoError(t, replica.publish(t, replica.config, store))
	require.Equal(t, model.RecordRevoked, recordStatus(t, store, retired.ID), "fresh replacement proof still revokes the actually retired UID")
	require.Equal(t, model.RecordActive, recordStatus(t, store, current.ID))
}
