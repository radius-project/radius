// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"testing"
	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func authorityService(t *testing.T, f *serviceFixture) *ComponentService {
	t.Helper()
	backends := newBackends(t, map[string]database.Client{dynamicRP: f.db, appsRP: f.db})
	component, err := NewComponentService(backends, f.service, f.options.Identity)
	require.NoError(t, err)
	return component
}

func TestAuthorityReturnsOnlyTheAssignedComponentsOperation(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	component := authorityService(t, f)

	authority, err := component.Authority(f.ctx, f.env)
	require.NoError(t, err)
	require.Equal(t, f.env.RecordID, authority.Record.ID)
	require.Equal(t, f.env.OperationID, authority.Operation.ID)
	require.Equal(t, holder, authority.Operation.Approval.AssignedComponent)
	require.Nil(t, authority.Operation.Lease, "the lease and attempt never leave UCP")
	require.Nil(t, authority.Operation.Result)
	require.Empty(t, authority.Ancestors)
	require.Nil(t, authority.OwnedOutput)

	_, err = component.Authority(context.WithValue(t.Context(), testIdentityKey{}, appsRP), f.env)
	require.ErrorIs(t, err, &database.ErrNotFound{}, "another component cannot learn the operation exists")
	_, err = component.Authority(context.WithValue(t.Context(), testIdentityKey{}, bicepDE), f.env)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	_, err = component.Authority(t.Context(), f.env)
	denialCode(t, err, v1.CodeInvalidAuthenticationInfo)
	missing := f.env
	missing.OperationID = uuid.New().String()
	_, err = component.Authority(f.ctx, missing)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	_, err = component.Authority(f.ctx, model.Envelope{RecordID: "not-a-uuid", OperationID: f.env.OperationID})
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestAuthorityReturnsTheAncestorChain(t *testing.T) {
	f, rootID := nestedServiceFixture(t)
	authority, err := authorityService(t, f).Authority(f.ctx, f.env)
	require.NoError(t, err)
	require.Len(t, authority.Ancestors, 2)
	require.Equal(t, authority.Record.Approval.ParentRecordID, authority.Ancestors[0].ID)
	require.Equal(t, rootID, authority.Ancestors[1].ID)

	// A missing ancestor is omitted, so the receiver's ancestor check fails closed.
	key, err := model.RecordKey(rootID)
	require.NoError(t, err)
	require.NoError(t, f.authority.Delete(t.Context(), key))
	authority, err = authorityService(t, f).Authority(f.ctx, f.env)
	require.NoError(t, err)
	require.Len(t, authority.Ancestors, 1)
}

func TestAuthorityIncludesTheOwnedOutputOfADeleteOnlyRecord(t *testing.T) {
	f, backend := sourceServiceFixture(t, true)
	authority, err := authorityService(t, f).Authority(f.ctx, f.env)
	require.NoError(t, err)
	require.NotNil(t, authority.OwnedOutput)
	require.Equal(t, authority.Record.Approval.Provenance.Ref(), authority.OwnedOutput.Origin)

	key, err := model.OwnedOutputKey(f.work.ResourceID)
	require.NoError(t, err)
	require.NoError(t, backend.Client.Delete(t.Context(), key))
	authority, err = authorityService(t, f).Authority(f.ctx, f.env)
	require.NoError(t, err)
	require.Nil(t, authority.OwnedOutput, "a missing entry is absent, so the receiver denies the delete")
}
