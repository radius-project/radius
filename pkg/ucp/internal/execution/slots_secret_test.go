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
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/stretchr/testify/require"
)

var testSlotKey = bytes.Repeat([]byte{7}, MinSlotKeyBytes)

// secretStore is a Radius resource whose listSecrets action returns secrets
// a body takes at run time.
const secretStore = authorityScope + "/providers/Applications.Core/secretStores/s"

// secretSlotHarness plans a write of slotSource, the listSecrets action of
// secretStore, and a write of authorityTarget whose /properties/url is the
// action's /password and whose /properties/conn combines slotSource's
// /properties/host with it.
func secretSlotHarness(t *testing.T, key []byte) (*contractHarness, CallbackAnchor) {
	t.Helper()
	h := newContractHarness(t)
	h.r.options.SlotKey = key
	h.r.options.Router.(*routerFake).owners["applications.core/secretstores"] = testOwner
	h.f.checkBodies = true
	digest, secure, runtime, err := preflight.PinSlotBody([]byte(`{"properties":{"image":"x","url":{"$runtime":true},"conn":{"$runtime":true}}}`))
	require.NoError(t, err)
	require.Equal(t, []string{"/properties/conn", "/properties/url"}, runtime)
	web := model.ApprovedBody{Method: http.MethodPut, Target: authorityTarget, Digest: digest, SecurePaths: secure}
	web.Slots = []model.BodySlot{
		{Path: "/properties/conn", Render: model.RenderFormat, Parts: []model.SlotPart{
			{Text: "Server="}, {Source: slotSource, Output: "/properties/host"},
			{Text: ";Password="}, {Source: secretStore, Action: "listSecrets", Output: "/password"},
		}},
		{Path: "/properties/url", Source: secretStore, Action: "listSecrets", Output: "/password"},
	}
	h.f.plan.Requests = []Route{
		{Method: http.MethodPut, Path: slotSource},
		{Method: http.MethodPost, Path: secretStore + "/listSecrets"},
		{Method: http.MethodPut, Path: authorityTarget},
	}
	h.f.plan.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, slotSource, `{"properties":{}}`), web}
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	return h, rootAnchor(t, h.r.options.Store, record.ID)
}

func secretWebBody(url, conn string) string {
	return `{"properties":{"image":"x","url":"` + url + `","conn":"` + conn + `"}}`
}

// UCP pins the first successful response of a list action a slot reads, as
// keyed digests only, and checks secret and combined values against it.
func TestCallbackSecretSlots(t *testing.T) {
	const secret = "s3cret-pw"
	list := secretStore + "/listSecrets"
	secretOp := func(t *testing.T, h *contractHarness, anchor CallbackAnchor) *model.OperationRead {
		binding, err := refBinding(h.r.options.Catalog, model.SlotRef{Source: secretStore, Action: "listSecrets", Output: "/password"})
		require.NoError(t, err)
		read, err := latestCallbackOperation(t.Context(), h.r.options.Store, anchor.Envelope.RecordID, binding)
		require.NoError(t, err)
		require.NotNil(t, read)
		return read
	}

	t.Run("pinned", func(t *testing.T) {
		h, anchor := secretSlotHarness(t, testSlotKey)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget,
			secretWebBody(secret, "Server=h1;Password="+secret), recordingTransport{}), "no evidence before the sources")
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`, recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodPost, list, "", recordingTransport{body: `{"password":"` + secret + `","other":"x"}`}))

		read := secretOp(t, h, anchor)
		require.Empty(t, read.Operation.Outputs)
		require.Len(t, read.Operation.SecretOutputs, 1)
		pinned := read.Operation.SecretOutputs[0]
		require.Equal(t, "/password", pinned.Output)
		require.True(t, strings.HasPrefix(pinned.Digest, "hmac-sha256:"))
		stored, err := json.Marshal(read)
		require.NoError(t, err)
		for _, leak := range []string{secret, publicDigest(nil, []byte(`"`+secret+`"`)), publicDigest(nil, []byte(secret))} {
			require.NotContains(t, string(stored), leak, "the store keeps neither the secret nor an unkeyed digest")
		}

		_ = h.call(t, anchor, http.MethodPost, list, "", recordingTransport{body: `{"password":"other"}`})
		require.Equal(t, read.Operation.SecretOutputs, secretOp(t, h, anchor).Operation.SecretOutputs, "the first response stays pinned")

		for name, body := range map[string]string{
			"other secret":          secretWebBody("other", "Server=h1;Password="+secret),
			"other combined secret": secretWebBody(secret, "Server=h1;Password=other"),
			"other combined host":   secretWebBody(secret, "Server=h2;Password="+secret),
		} {
			require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget, body, recordingTransport{}), name)
		}
		require.Empty(t, h.call(t, anchor, http.MethodPut, authorityTarget, secretWebBody(secret, "Server=h1;Password="+secret), recordingTransport{}))
	})

	t.Run("failed action pins nothing", func(t *testing.T) {
		h, anchor := secretSlotHarness(t, testSlotKey)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`, recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodPost, list, "", recordingTransport{status: http.StatusConflict, body: `{"password":"` + secret + `"}`}))
		require.Empty(t, secretOp(t, h, anchor).Operation.SecretOutputs)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget,
			secretWebBody(secret, "Server=h1;Password="+secret), recordingTransport{}))
	})

	// Without the slot key UCP keeps no secret evidence, so secret slots
	// deny; slots without secrets are unaffected (see TestCallbackRuntimeSlots,
	// whose runtime has no key).
	t.Run("missing key fails closed", func(t *testing.T) {
		h, anchor := secretSlotHarness(t, nil)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`, recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodPost, list, "", recordingTransport{body: `{"password":"` + secret + `"}`}))
		stored, err := json.Marshal(secretOp(t, h, anchor))
		require.NoError(t, err)
		require.NotContains(t, string(stored), secret)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget,
			secretWebBody(secret, "Server=h1;Password="+secret), recordingTransport{}))
	})

	// A rotated key no longer verifies evidence pinned under the old one.
	t.Run("rotated key fails closed", func(t *testing.T) {
		h, anchor := secretSlotHarness(t, testSlotKey)
		require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`, recordingTransport{body: `{"properties":{"host":"h1"}}`}))
		require.Empty(t, h.call(t, anchor, http.MethodPost, list, "", recordingTransport{body: `{"password":"` + secret + `"}`}))
		h.r.options.SlotKey = bytes.Repeat([]byte{9}, MinSlotKeyBytes)
		require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget,
			secretWebBody(secret, "Server=h1;Password="+secret), recordingTransport{}))
	})
}

// A nested deployment's listOutputsWithSecureValues pins secret evidence on
// the deployment's callback operation: the first 200 response after the
// deployment succeeded, keyed.
func TestReadSecretOutputsPinsFirstResponse(t *testing.T) {
	h, anchor := slotHarness(t)
	h.r.options.SlotKey = testSlotKey
	recordID := anchor.Envelope.RecordID
	binding, err := sourceBinding(h.r.options.Catalog, slotSource)
	require.NoError(t, err)
	outputs := []slotOutput{{Output: "/credential", Renders: []string{model.RenderFormat}}}
	read := func(status int, body string) {
		resp := &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
		h.r.readOutputs(recordID, binding, outputs, true)(t.Context(), resp, nil)
	}
	ref := model.SlotRef{Source: slotSource, Action: model.ListOutputsWithSecureValues, Output: "/credential"}
	evidence := evidenceFor(h.r.options.Store, h.r.options.Catalog, testSlotKey, recordID)
	matches := func(value string) bool {
		e, ok, err := evidence(t.Context(), ref)
		require.NoError(t, err)
		return ok && e.matchValue([]byte(`"`+value+`"`))
	}

	read(http.StatusOK, `{"credential":"early"}`)
	require.False(t, matches("early"), "no evidence before the deployment succeeds")
	require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`, recordingTransport{body: `{"properties":{}}`}))
	read(http.StatusNotFound, `{"credential":"gone"}`)
	require.False(t, matches("gone"), "only a 200 response pins")
	read(http.StatusOK, `{"credential":"first-secret-value"}`)
	read(http.StatusOK, `{"credential":"second-secret-value"}`)
	require.True(t, matches("first-secret-value"))
	require.False(t, matches("second-secret-value"), "a later response does not replace the first")
	pinned, err := latestCallbackOperation(t.Context(), h.r.options.Store, recordID, binding)
	require.NoError(t, err)
	stored, err := json.Marshal(pinned)
	require.NoError(t, err)
	require.NotContains(t, string(stored), "first-secret-value")
	require.Len(t, pinned.Operation.SecretOutputs, 1)
	_, ok, err := evidenceFor(h.r.options.Store, h.r.options.Catalog, nil, recordID)(t.Context(), ref)
	require.NoError(t, err)
	require.False(t, ok, "without the key no secret output has evidence")
}

// claimingProvider answers like a provider frontend that claims the routed
// operation and answers synchronously. With complete set it completes the
// operation as succeeded before answering, as the frontend does for a
// synchronous success; otherwise it leaves its claim running.
type claimingProvider struct {
	t        *testing.T
	store    *Store
	complete bool
	body     string
}

func (p *claimingProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	envelope, err := model.EnvelopeFromHeader(req.Header)
	require.NoError(p.t, err)
	read, err := p.store.GetOperation(req.Context(), envelope.RecordID, envelope.OperationID)
	require.NoError(p.t, err)
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	require.NoError(p.t, err)
	claim, err := p.store.ClaimOperation(req.Context(), envelope, testOwner,
		model.RoutedWork{ResourceID: read.Operation.Approval.ResourceID, Action: read.Operation.Approval.Action, Input: input}, DefaultLeaseDuration)
	require.NoError(p.t, err)
	require.Equal(p.t, model.OperationRunning, claim.Operation.Status)
	if p.complete {
		_, err = p.store.CompleteOperation(req.Context(), envelope, testOwner, claim.Attempt(), model.OperationSucceeded, json.RawMessage(`{"state":"Succeeded"}`))
		require.NoError(p.t, err)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(p.body)), Request: req}, nil
}

// A provider that claims a synchronous listSecrets action owns its
// operation, so UCP's finalizer cannot end it. The secret evidence counts
// only once the provider completes the operation as succeeded, and a value
// other than the pinned one is still denied.
func TestCallbackSecretSlotsClaimedSynchronousAction(t *testing.T) {
	const secret = "s3cret-pw"
	for _, complete := range []bool{false, true} {
		t.Run(map[bool]string{false: "left running", true: "completed"}[complete], func(t *testing.T) {
			h, anchor := secretSlotHarness(t, testSlotKey)
			require.Empty(t, h.call(t, anchor, http.MethodPut, slotSource, `{"properties":{}}`, recordingTransport{body: `{"properties":{"host":"h1"}}`}))

			out, denied := bindProxy(h.r, stamped(t, h.submitter, anchor, http.MethodPost,
				"http://applications-rp"+secretStore+"/listSecrets?api-version="+testAPIVersion, ""))
			require.Nil(t, denied)
			provider := &claimingProvider{t: t, store: h.r.options.Store, complete: complete, body: `{"password":"` + secret + `"}`}
			transport, err := NewEnvelopeTransport(provider, "radius-system", []string{"applications-rp", "dynamic-rp", "bicep-de"})
			require.NoError(t, err)
			resp, err := transport.RoundTrip(out)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			require.Equal(t, v1.CodeGrantScopeExceeded, h.call(t, anchor, http.MethodPut, authorityTarget,
				secretWebBody("other", "Server=h1;Password=other"), recordingTransport{}), "a mismatched value is denied")
			code := h.call(t, anchor, http.MethodPut, authorityTarget, secretWebBody(secret, "Server=h1;Password="+secret), recordingTransport{})
			if complete {
				require.Empty(t, code, "the completed action's evidence admits the dependent write")
			} else {
				require.Equal(t, v1.CodeGrantScopeExceeded, code, "a running action has no evidence")
			}
		})
	}
}
