// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz/execution"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

func TestServiceCreateStatusAdvertisesDefaultRetryAfter(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
	obj, err := f.db.Get(t.Context(), f.statusID(t))
	require.NoError(t, err)
	var status statusmanager.Status
	require.NoError(t, obj.As(&status))
	require.Equal(t, v1.DefaultRetryAfterDuration, status.RetryAfter)
}

func TestHTTPHandlerBudgetsEncodedPayloadsAndLimitsDecodedSizes(t *testing.T) {
	h := newHTTPFixture(t, "PUT", nil)
	m := h.m
	ctx := verifiedTokenContext(t, m.now, "dynamic-rp")

	// A routed body within the decoded limit exceeds 4 MiB once base64-encoded
	// but still reaches the claim authority, which rejects the changed input.
	claim := wire.ClaimRequest{Envelope: m.env, Work: m.work}
	claim.Work.Input.Body = []byte(`"` + strings.Repeat("a", int(execution.MaxRoutedBodyBytes)-2) + `"`)
	encoded, err := json.Marshal(claim)
	require.NoError(t, err)
	require.Greater(t, len(encoded), 4<<20)
	response := h.post(t, ctx, "claim", string(encoded))
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())

	claim.Work.Input.Body = []byte(`"` + strings.Repeat("a", int(execution.MaxRoutedBodyBytes)-1) + `"`)
	response = h.post(t, ctx, "claim", claim)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())

	save := wire.Save{Operation: wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work},
		Object: wire.Object{ID: resourceID, Data: json.RawMessage(`"` + strings.Repeat("a", int(maxObjectBytes)) + `"`)}, CreateOnly: true}
	response = h.post(t, ctx, "save", save)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Zero(t, m.db.saves)
}
