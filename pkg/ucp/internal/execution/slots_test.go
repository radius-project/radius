/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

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

// slotSource is the write whose output the container body of slotHarness
// takes at run time.
const slotSource = authorityScope + "/providers/Applications.Core/containers/db"

// slotHarness plans a write of slotSource and a write of authorityTarget
// whose /properties/url is the /properties/host output of slotSource.
func slotHarness(t *testing.T) (*contractHarness, CallbackAnchor) {
	t.Helper()
	h := newContractHarness(t)
	h.f.checkBodies = true
	web := slottedBody(t, `{"properties":{"image":"x","url":{"$runtime":true}}}`)
	h.f.plan.Requests = []Route{{Method: http.MethodPut, Path: slotSource}, {Method: http.MethodPut, Path: authorityTarget}}
	h.f.plan.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, slotSource, `{"properties":{}}`), web}
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	return h, rootAnchor(t, h.r.options.Store, record.ID)
}

// slottedBody pins body, whose only runtime value is /properties/url, as the
// approved PUT of authorityTarget taking /properties/host of slotSource.
func slottedBody(t *testing.T, body string) model.ApprovedBody {
	t.Helper()
	digest, secure, runtime, err := preflight.PinSlotBody([]byte(body))
	require.NoError(t, err)
	require.Equal(t, []string{"/properties/url"}, runtime)
	return model.ApprovedBody{Method: http.MethodPut, Target: authorityTarget, Digest: digest, SecurePaths: secure,
		Slots: []model.BodySlot{{Path: "/properties/url", Source: slotSource, Output: "/properties/host"}}}
}

// call sends method on path under anchor with body after setting the
// provider's response, and returns the denial code, or "" when admitted.
func (h *contractHarness) call(t *testing.T, anchor CallbackAnchor, method, path, body string, provider recordingTransport) string {
	t.Helper()
	*h.next = provider
	out, status, code := h.send(t, stamped(t, h.submitter, anchor, method, "http://applications-rp"+path+"?api-version="+testAPIVersion, body))
	if out == nil {
		require.NotZero(t, status)
		return code
	}
	return ""
}

func webBody(url string) string { return `{"properties":{"image":"x","url":` + url + `}}` }

// A body value the engine takes from an earlier write's output matches its
// approval only when it is the value UCP saw the write's resource return once
// the write succeeded: in the write's own response, or a later read of it.
func TestCallbackRuntimeSlots(t *testing.T) {
	t.Run("synchronous write", func(t *testing.T) {
		h, anchor := slotHarness(t)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}),
			"no evidence before the source write")
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`,
			recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		for name, url := range map[string]string{"other value": `"h2"`, "other type": `["h1"]`, "null": `null`} {
			require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(url), recordingTransport{}), name)
		}
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, `{"properties":{"image":"x"}}`, recordingTransport{}),
			"a missing value is not the output")
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, `{"properties":{"image":"y","url":"h1"}}`, recordingTransport{}),
			"the slot binds only its value")
		require.Empty(t, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})

	t.Run("asynchronous write", func(t *testing.T) {
		h, anchor := slotHarness(t)
		async := recordingTransport{status: http.StatusCreated, body: `{"properties":{"host":"early"}}`,
			header: http.Header{"Azure-Asyncoperation": {"http://applications-rp" + asyncStatusPath}}}
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`, async))
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"early"}}`}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"early"`), recordingTransport{}),
			"neither the accepted response nor a read before success is evidence")

		require.Empty(t, h.call(t, anchor, http.MethodGet, asyncStatusPath, "", recordingTransport{body: `{"status":"Succeeded"}`}))
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{status: http.StatusNotFound, body: `{"properties":{"host":"gone"}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h2"}}`}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"gone"`), recordingTransport{}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h2"`), recordingTransport{}),
			"a later read does not replace the first final read")
		require.Empty(t, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})

	// UCP pins the response the engine consumed: the synchronous result of
	// the write, or the first final read after an asynchronous write.
	t.Run("later reads do not change evidence", func(t *testing.T) {
		h, anchor := slotHarness(t)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`,
			recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		evidence := func() []model.OutputDigest {
			binding, err := sourceBinding(h.r.options.Catalog, slotSource)
			require.NoError(t, err)
			read, err := latestCallbackOperation(t.Context(), h.r.options.Store, anchor.Envelope.RecordID, binding)
			require.NoError(t, err)
			return read.Operation.Outputs
		}
		pinned := evidence()
		require.Len(t, pinned, 1)
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h2"}}`}))
		require.Equal(t, pinned, evidence(), "a later read does not change the pinned digest")
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h2"`), recordingTransport{}))
		require.Empty(t, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})

	t.Run("a pinned response without the output", func(t *testing.T) {
		h, anchor := slotHarness(t)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`,
			recordingTransport{body: `{"properties":{}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}),
			"a later read cannot supply an output the pinned response lacked")
	})

	t.Run("evidence is the record's own", func(t *testing.T) {
		h, anchor := slotHarness(t)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`,
			recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		other := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		otherAnchor := rootAnchor(t, h.r.options.Store, other.ID)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, otherAnchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})

	t.Run("failed write records nothing", func(t *testing.T) {
		h, anchor := slotHarness(t)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`,
			recordingTransport{status: http.StatusConflict, body: `{"properties":{"host":"h1"}}`}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})

	t.Run("only digests are kept", func(t *testing.T) {
		h, anchor := slotHarness(t)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`,
			recordingTransport{body: `{"properties":{"host":"s3cret-host","other":"x"}}`}))
		binding, err := sourceBinding(h.r.options.Catalog, slotSource)
		require.NoError(t, err)
		read, err := latestCallbackOperation(t.Context(), h.r.options.Store, anchor.Envelope.RecordID, binding)
		require.NoError(t, err)
		require.Len(t, read.Operation.Outputs, 1)
		require.Equal(t, "/properties/host", read.Operation.Outputs[0].Output)
		require.NotContains(t, read.Operation.Outputs[0].Digest, "s3cret")
	})
}

// Without evidence, a body with slots never matches; a body without them is
// unaffected.
func TestCheckApprovedBodySlotsNeedEvidence(t *testing.T) {
	t.Parallel()
	web := slottedBody(t, `{"properties":{"url":{"$runtime":true}}}`)
	require.Error(t, checkApprovedBody([]model.ApprovedBody{web}, http.MethodPut, authorityTarget, []byte(`{"properties":{"url":"h"}}`)))
	failing := func(context.Context, string, string) (string, bool, error) { return "", false, context.Canceled }
	require.ErrorIs(t, checkApprovedBodyWith(t.Context(), []model.ApprovedBody{web}, http.MethodPut, authorityTarget, []byte(`{"properties":{"url":"h"}}`), failing), context.Canceled)
	plain := approvedBody(t, http.MethodPut, authorityTarget, `{"properties":{"url":"h"}}`)
	require.NoError(t, checkApprovedBody([]model.ApprovedBody{web, plain}, http.MethodPut, authorityTarget, []byte(`{"properties":{"url":"h"}}`)))
}

// A slot denial names the slot's path, but neither value nor digest, in the
// error and in the public denial message, whether its value is missing, its
// evidence is missing, or the two differ.
func TestSlotDenialNamesPath(t *testing.T) {
	t.Parallel()
	web := slottedBody(t, `{"properties":{"url":{"$runtime":true}}}`)
	match, err := preflight.Digest([]byte(`"h1"`))
	require.NoError(t, err)
	evidence := func(digest string) outputEvidence {
		return func(context.Context, string, string) (string, bool, error) { return digest, digest != "", nil }
	}
	cases := map[string]struct {
		body     string
		evidence outputEvidence
	}{
		"mismatched value":     {body: `{"properties":{"url":"h2"}}`, evidence: evidence(match)},
		"missing evidence":     {body: `{"properties":{"url":"h1"}}`, evidence: evidence("")},
		"no evidence here":     {body: `{"properties":{"url":"h1"}}`},
		"marker left in place": {body: `{"properties":{"url":{"$runtime":true}}}`, evidence: evidence(match)},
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
