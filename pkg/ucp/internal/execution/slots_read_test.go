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
	"net/http"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

// readSlotHarness plans a read of the existing resource slotSource and a
// write of authorityTarget whose /properties/url is the /properties/host
// output of that read.
func readSlotHarness(t *testing.T) (*contractHarness, CallbackAnchor) {
	t.Helper()
	h := newContractHarness(t)
	h.f.checkBodies = true
	web := slottedBody(t, `{"properties":{"image":"x","url":{"$runtime":true}}}`)
	web.Slots[0].SourceKind = model.SlotSourceRead
	h.f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}}
	h.f.plan.Reads = []Route{{Method: http.MethodGet, Path: slotSource}}
	h.f.plan.Bodies = []model.ApprovedBody{web}
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	return h, rootAnchor(t, h.r.options.Store, record.ID)
}

// A body value the engine takes from an existing resource's output matches
// its approval only when it is the value of the first 200 response UCP
// proxied to a read of that resource under the record.
func TestCallbackReadRuntimeSlots(t *testing.T) {
	t.Run("first successful read pins", func(t *testing.T) {
		h, anchor := readSlotHarness(t)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}),
			"no evidence before the read")
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{status: http.StatusNotFound, body: `{"properties":{"host":"gone"}}`}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"gone"`), recordingTransport{}),
			"a failed read is not evidence")
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h1","other":"x"}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h2"}}`}))

		pinned, err := h.r.options.Store.readEvidence(t.Context(), anchor.Envelope.RecordID, slotSource)
		require.NoError(t, err)
		require.Len(t, pinned, 1, "UCP pins only the outputs slots read")
		require.Equal(t, "/properties/host", pinned[0].Output)
		require.NotContains(t, pinned[0].Digest, "h1", "UCP keeps only digests")

		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h2"`), recordingTransport{}),
			"a later read does not replace the first")
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, `{"properties":{"image":"x"}}`, recordingTransport{}),
			"a missing value is not the output")
		require.Empty(t, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})

	t.Run("a pinned response without the output", func(t *testing.T) {
		h, anchor := readSlotHarness(t)
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}),
			"a later read cannot supply an output the pinned response lacked")
	})

	t.Run("evidence is the record's own", func(t *testing.T) {
		h, anchor := readSlotHarness(t)
		require.Empty(t, h.call(t, anchor, http.MethodGet, slotSource, "", recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		other := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		otherAnchor := rootAnchor(t, h.r.options.Store, other.ID)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, otherAnchor, http.MethodPut, authorityTarget, webBody(`"h1"`), recordingTransport{}))
	})
}

// A read's pinned outputs need an active record, and cleanup removes them
// with their record.
func TestReadOutputsLifecycle(t *testing.T) {
	h, anchor := readSlotHarness(t)
	s := h.r.options.Store
	digests := []model.OutputDigest{{Output: "/properties/host", Digest: "sha256:00"}}
	require.Error(t, s.recordReadOutputs(t.Context(), "missing", slotSource, digests))

	require.NoError(t, s.recordReadOutputs(t.Context(), anchor.Envelope.RecordID, slotSource, digests))
	require.NoError(t, s.recordReadOutputs(t.Context(), anchor.Envelope.RecordID, slotSource,
		[]model.OutputDigest{{Output: "/properties/host", Digest: "sha256:11"}}), "a second pin is ignored")
	pinned, err := s.readEvidence(t.Context(), anchor.Envelope.RecordID, slotSource)
	require.NoError(t, err)
	require.Equal(t, digests, pinned)

	record, _, err := s.GetRecord(t.Context(), anchor.Envelope.RecordID)
	require.NoError(t, err)
	s.now = func() time.Time { return record.ExpiresAt.Add(Retention) }
	require.NoError(t, s.Cleanup(t.Context()))
	pinned, err = s.readEvidence(t.Context(), anchor.Envelope.RecordID, slotSource)
	require.NoError(t, err)
	require.Nil(t, pinned)
}
