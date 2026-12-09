// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"net/http"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/stretchr/testify/require"
)

func TestCallbackRuntimeSlotsExtended(t *testing.T) {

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
}
