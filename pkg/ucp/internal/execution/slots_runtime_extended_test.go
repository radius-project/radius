// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/stretchr/testify/require"
)

// A slot denial names the slot's path, but neither value nor digest, in the
// error and in the public denial message, whether its value is missing, its
// evidence is missing, or the two differ.
func TestSlotDenialNamesPath(t *testing.T) {
	t.Parallel()
	web := slottedBody(t, `{"properties":{"url":{"$runtime":true}}}`)
	match, err := preflight.Digest([]byte(`"h1"`))
	require.NoError(t, err)
	evidence := func(digest string) outputEvidence {
		return func(context.Context, model.SlotRef) (slotEvidence, bool, error) {
			return slotEvidence{digest: model.OutputDigest{Digest: digest}, seal: publicDigest}, digest != "", nil
		}
	}
	cases := map[string]struct {
		body     string
		evidence outputEvidence
	}{
		"mismatched value": {body: `{"properties":{"url":"h2"}}`, evidence: evidence(match)},
		"missing evidence": {body: `{"properties":{"url":"h1"}}`, evidence: evidence("")},
		"no evidence here": {body: `{"properties":{"url":"h1"}}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := checkApprovedBodyWith(t.Context(), []model.ApprovedBody{web}, http.MethodPut, authorityTarget, []byte(tc.body), tc.evidence)
			slot, ok := errors.AsType[*slotEvidenceError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, "/properties/url", slot.Path)
			require.ErrorContains(t, err, `runtime slot "/properties/url" evidence missing or mismatched`)
			require.NotContains(t, err.Error(), match)
		})
	}
	require.NoError(t, checkApprovedBodyWith(t.Context(), []model.ApprovedBody{web}, http.MethodPut, authorityTarget, []byte(`{"properties":{"url":"h1"}}`), evidence(match)))

	cause := fmt.Errorf("%w: %w", ErrUnplannedBody, &slotEvidenceError{Path: "/properties/url"})
	rec := httptest.NewRecorder()
	response := ErrorResponse(t.Context(), deny(v1.CodeGrantScopeExceeded, http.MethodPut, authorityTarget, cause), http.MethodPut, authorityTarget)
	require.NoError(t, response.Apply(t.Context(), rec, httptest.NewRequest(http.MethodPut, "/", nil)))
	var body v1.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, v1.CodeGrantScopeExceeded, body.Error.Code)
	require.Contains(t, body.Error.Message, `runtime slot "/properties/url" evidence missing or mismatched`)
}

// The engine's runtime slot reports, from deployment engine #746, approve
// each slot with the consumer's dependency as its source and the output
// exactly as the engine reported it.
func TestBodySlotsDeploymentEngineVectors(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("preflight/testdata/de_runtime_slot_vectors.json")
	require.NoError(t, err)
	var vectors struct {
		Cases []struct {
			Name   string          `json:"name"`
			Report json.RawMessage `json:"report"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(data, &vectors))
	want := map[string][]model.BodySlot{
		"resource-properties": {
			{Path: "/properties/a~1b~0/0", Source: "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/applications/source", Output: "/properties/Host"},
			{Path: "/properties/url", Source: "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/applications/source", Output: "/properties/host"},
		},
		"module-output": {
			{Path: "/properties/url", Source: "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/child", Output: "/properties/outputs/endpoint/value"},
		},
	}
	require.Len(t, vectors.Cases, len(want))
	for _, v := range vectors.Cases {
		result, err := preflight.DecodeResult(v.Report)
		require.NoError(t, err, v.Name)
		level := map[string]preflight.Operation{}
		for _, op := range result.Deployment.Operations {
			level[op.OperationID] = op
		}
		var got []model.BodySlot
		for _, op := range result.Deployment.Operations {
			slots, err := bodySlots(op, level)
			require.NoError(t, err, v.Name)
			got = append(got, slots...)
		}
		require.Equal(t, want[v.Name], got, v.Name)
	}
}
