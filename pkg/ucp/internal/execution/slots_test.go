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
	"net/http"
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
			recordingTransport{body: `{"properties":{"host":"h1","other":"x"}}`}))
		binding, err := sourceBinding(h.r.options.Catalog, slotSource)
		require.NoError(t, err)
		read, err := latestCallbackOperation(t.Context(), h.r.options.Store, anchor.Envelope.RecordID, binding)
		require.NoError(t, err)
		require.Len(t, read.Operation.Outputs, 1, "UCP pins only the outputs slots read")
		require.Equal(t, "/properties/host", read.Operation.Outputs[0].Output)
		require.NotContains(t, read.Operation.Outputs[0].Digest, "h1", "UCP keeps only digests")
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`null`), recordingTransport{}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, `{"properties":{"image":"x"}}`, recordingTransport{}),
			"a missing value is not the output")
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, `{"properties":{"image":"y","url":"h1"}}`, recordingTransport{}),
			"the slot binds only its value")
		require.Empty(t, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})
}

// Without evidence, a body with slots never matches; a body without them is
// unaffected.
func TestCheckApprovedBodySlotsNeedEvidence(t *testing.T) {
	t.Parallel()
	web := slottedBody(t, `{"properties":{"url":{"$runtime":true}}}`)
	require.Error(t, checkApprovedBody([]model.ApprovedBody{web}, http.MethodPut, authorityTarget, []byte(`{"properties":{"url":"h"}}`)))
	failing := func(context.Context, model.SlotRef) (slotEvidence, bool, error) {
		return slotEvidence{}, false, context.Canceled
	}
	require.ErrorIs(t, checkApprovedBodyWith(t.Context(), []model.ApprovedBody{web}, http.MethodPut, authorityTarget, []byte(`{"properties":{"url":"h"}}`), failing), context.Canceled)
	plain := approvedBody(t, http.MethodPut, authorityTarget, `{"properties":{"url":"h"}}`)
	require.NoError(t, checkApprovedBody([]model.ApprovedBody{web, plain}, http.MethodPut, authorityTarget, []byte(`{"properties":{"url":"h"}}`)))
}
