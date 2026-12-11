// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

const (
	containerID = "/planes/radius/local/resourcegroups/g/providers/Applications.Core/containers/web"
	otherID     = "/planes/radius/local/resourcegroups/g/providers/Applications.Core/containers/other"
)

// stored returns the provider state UCP holds for id as JSON, or "null".
func (h *harness) stored(t *testing.T, id string) string {
	t.Helper()
	obj, err := h.state.Get(t.Context(), id)
	if errors.Is(err, &database.ErrNotFound{}) {
		return "null"
	}
	require.NoError(t, err)
	data, err := json.Marshal(obj)
	require.NoError(t, err)
	return string(data)
}

func TestApplicationsRPAssignedWriteSucceeds(t *testing.T) {
	h := newHarness(t)
	op := h.claim(t, h.queue(t, containerID, applicationsRP), applicationsRP)
	rp := h.client(t, applicationsRP)

	saved, err := rp.Save(t.Context(), dataaccess.Save{Operation: op, CreateOnly: true,
		Object: dataaccess.Object{ID: containerID, Data: json.RawMessage(`{"properties":{"provisioningState":"Accepted"}}`)}})
	require.NoError(t, err)
	require.NotEmpty(t, saved.ETag)

	got, err := rp.Get(t.Context(), dataaccess.Read{Target: containerID})
	require.NoError(t, err)
	require.Equal(t, saved.ETag, got.ETag)

	_, err = rp.Save(t.Context(), dataaccess.Save{Operation: op, ETag: saved.ETag,
		Object: dataaccess.Object{ID: containerID, Data: json.RawMessage(`{"properties":{"provisioningState":"Updating"}}`)}})
	require.NoError(t, err)

	require.NoError(t, rp.SetState(t.Context(), dataaccess.State{Operation: op, Target: containerID, State: "Succeeded"}))
	require.Contains(t, h.stored(t, containerID), `"provisioningState":"Succeeded"`)
}

func TestApplicationsRPUnassignedWritesAreDeniedAndLeaveStateUnchanged(t *testing.T) {
	h := newHarness(t)
	op := h.claim(t, h.queue(t, containerID, applicationsRP), applicationsRP)
	saved, err := h.client(t, applicationsRP).Save(t.Context(), dataaccess.Save{Operation: op, CreateOnly: true,
		Object: dataaccess.Object{ID: containerID, Data: json.RawMessage(`{"properties":{"value":"original"}}`)}})
	require.NoError(t, err)
	before := h.stored(t, containerID)

	tamper := func(edit func(*dataaccess.Operation)) dataaccess.Operation {
		op := op
		op.Work.Input.Body = append([]byte(nil), op.Work.Input.Body...)
		edit(&op)
		return op
	}
	save := func(op dataaccess.Operation) func(*dataaccess.Client) error {
		return func(c *dataaccess.Client) error {
			_, err := c.Save(t.Context(), dataaccess.Save{Operation: op, ETag: saved.ETag,
				Object: dataaccess.Object{ID: containerID, Data: json.RawMessage(`{"properties":{"value":"rogue"}}`)}})
			return err
		}
	}

	// The revoked case ends the record, so it runs last.
	for _, tt := range []struct {
		name, caller string
		call         func(*dataaccess.Client) error
		// code is the denial; empty only where the server rejects without a stable code.
		code string
	}{
		{name: "rogue component presents applications-rp's operation", caller: "dynamic-rp", call: save(op), code: "OperationNotAssigned"},
		{name: "unauthenticated caller", caller: "not-a-component", call: save(op), code: "InvalidAuthenticationInfo"},
		{name: "assigned operation writes an unassigned deployment", caller: applicationsRP, code: "GrantScopeExceeded",
			call: func(c *dataaccess.Client) error {
				_, err := c.Save(t.Context(), dataaccess.Save{Operation: op, CreateOnly: true, Object: dataaccess.Object{ID: otherID, Data: json.RawMessage(`{}`)}})
				return err
			}},
		{name: "routed input differs from the approved input", caller: applicationsRP, code: "OperationInputMismatch",
			call: save(tamper(func(op *dataaccess.Operation) { op.Work.Input.Body = []byte(`{"properties":{"application":"/evil"}}`) }))},
		{name: "stale attempt generation", caller: applicationsRP, code: "OperationNotAssigned",
			call: save(tamper(func(op *dataaccess.Operation) { op.Attempt.Generation++ }))},
		{name: "operation not bound", caller: applicationsRP, call: save(dataaccess.Operation{})},
		{name: "rogue delete", caller: "dynamic-rp", code: "OperationNotAssigned", call: func(c *dataaccess.Client) error {
			return c.Delete(t.Context(), dataaccess.Target{Operation: op, Target: containerID, ETag: saved.ETag})
		}},
		{name: "rogue state change", caller: "dynamic-rp", code: "OperationNotAssigned", call: func(c *dataaccess.Client) error {
			return c.SetState(t.Context(), dataaccess.State{Operation: op, Target: containerID, State: "Failed"})
		}},
		{name: "revoked deployment", caller: applicationsRP, code: "ExecutionRecordNotActive", call: func(c *dataaccess.Client) error {
			record, etag, err := h.store.GetRecord(t.Context(), op.Envelope.RecordID)
			require.NoError(t, err)
			_, err = h.store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
			require.NoError(t, err)
			return save(op)(c)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call(h.client(t, tt.caller))
			require.Error(t, err)
			if tt.code != "" {
				var remote *dataaccess.RemoteError
				require.ErrorAs(t, err, &remote)
				require.Equal(t, tt.code, remote.Details.Code, remote.Error())
				require.Equal(t, authz.StatusForCode(tt.code), remote.Status, remote.Error())
			}
			require.JSONEq(t, before, h.stored(t, containerID))
			require.JSONEq(t, "null", h.stored(t, otherID))
		})
	}
}
