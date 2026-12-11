// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"testing"

	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func TestServiceRequiresExplicitSaveCondition(t *testing.T) {
	for _, tt := range []struct {
		name    string
		options []database.SaveOptions
	}{
		{"unconditional", nil},
		{"empty etag", []database.SaveOptions{database.WithETag("")}},
		{"contradictory", []database.SaveOptions{database.WithCreateOnly(), database.WithETag("etag")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, backend := sourceServiceFixture(t, false)
			err := f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), tt.options...)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			require.Zero(t, f.db.saves)
			require.Zero(t, backend.writes)
			_, err = f.db.Get(t.Context(), f.work.ResourceID)
			require.ErrorIs(t, err, &database.ErrNotFound{})
		})
	}
}

func TestServiceETagUpdateCannotCreateAndPreservesOwnership(t *testing.T) {
	f, backend := sourceServiceFixture(t, false)
	require.ErrorIs(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithETag("missing")), &database.ErrConcurrency{})
	require.Zero(t, backend.writes)
	_, err := f.db.Get(t.Context(), f.work.ResourceID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
	original, etag, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	writes := backend.writes
	obj, err := f.db.Get(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	obj.Data = map[string]any{"updated": true}
	require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag(obj.ETag)))
	current, currentETag, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	require.Equal(t, original, current)
	require.Equal(t, etag, currentETag)
	require.Equal(t, writes, backend.writes)
}
