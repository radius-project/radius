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
	"errors"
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

// The MAC of a secret output binds the record, operation, output and kind,
// each length-prefixed, so evidence never matches in another context.
func TestSlotMACDomainSeparation(t *testing.T) {
	t.Parallel()
	base := slotMAC(testSlotKey, "rec", "op", "/password", slotValueKind, []byte(`"v"`))
	require.True(t, strings.HasPrefix(base, "hmac-sha256:"))
	require.Equal(t, base, slotMAC(testSlotKey, "rec", "op", "/password", slotValueKind, []byte(`"v"`)))
	others := map[string]string{
		"key":        slotMAC(bytes.Repeat([]byte{8}, MinSlotKeyBytes), "rec", "op", "/password", slotValueKind, []byte(`"v"`)),
		"record":     slotMAC(testSlotKey, "rec2", "op", "/password", slotValueKind, []byte(`"v"`)),
		"operation":  slotMAC(testSlotKey, "rec", "op2", "/password", slotValueKind, []byte(`"v"`)),
		"output":     slotMAC(testSlotKey, "rec", "op", "/user", slotValueKind, []byte(`"v"`)),
		"kind":       slotMAC(testSlotKey, "rec", "op", "/password", renderedKind(model.RenderFormat), []byte(`"v"`)),
		"value":      slotMAC(testSlotKey, "rec", "op", "/password", slotValueKind, []byte(`"w"`)),
		"boundaries": slotMAC(testSlotKey, "re", "cop", "/password", slotValueKind, []byte(`"v"`)),
		"public":     publicDigest(nil, []byte(`"v"`)),
	}
	for name, mac := range others {
		require.NotEqual(t, base, mac, name)
	}
	require.NotEqual(t, slotMAC(testSlotKey, "r", "o", "/p", renderedKind(model.RenderFormat), []byte("x")),
		slotMAC(testSlotKey, "r", "o", "/p", renderedKind(model.RenderConcat), []byte("x")), "render modes are distinct kinds")
	require.Nil(t, usableSlotKey(testSlotKey[:MinSlotKeyBytes-1]))
}

// slotCase evidence: "db" is a write whose outputs are public; "list" is a
// list action whose outputs are secret.
var (
	dbRef   = func(output string) model.SlotPart { return model.SlotPart{Source: "db", Output: output} }
	listRef = func(output string) model.SlotPart {
		return model.SlotPart{Source: "list", Action: "listSecrets", Output: output}
	}
	textPart = func(s string) model.SlotPart { return model.SlotPart{Text: s} }
)

// pinnedEvidence pins the evidence slots read from responses, keyed by
// source, as the callback finalizers do; see vectorEvidence.
func pinnedEvidence(slots []model.BodySlot, responses map[string]string) outputEvidence {
	raw := map[string][]byte{}
	for source, response := range responses {
		raw[source] = []byte(response)
	}
	sources := map[model.SlotRef]string{{Source: "db"}: "db", {Source: "list", Action: "listSecrets"}: "list"}
	return vectorEvidence(renderedVectorReport{slots: slots, sources: sources}, raw)
}

// A combined slot's value matches only the approved text with each output's
// pinned rendering in its place. Array concat joins arrays one level.
func TestCheckCombinedSlots(t *testing.T) {
	t.Parallel()
	responses := map[string]string{
		"db": `{"host":"redis","port":6379,"tls":true,"ratio":1.5,"name":"name",` +
			`"o":{"z":"O'Brien","a":false},"a":[[2,1],null,{}],"s":"str"}`,
		"list": `{"password":"p@ss","b":[[4],3],"e":[]}`,
	}
	conn := model.BodySlot{Render: model.RenderFormat, Parts: []model.SlotPart{
		textPart("Server="), dbRef("/host"), textPart(";Password="), listRef("/password"),
	}}
	hostPort := model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/host"), textPart(":"), dbRef("/port")}}
	cases := []struct {
		name  string
		slot  model.BodySlot
		value string
		ok    bool
	}{
		{"mixed host and secret", conn, `"Server=redis;Password=p@ss"`, true},
		{"literal mismatch", conn, `"server=redis;Password=p@ss"`, false},
		{"secret part mismatch", conn, `"Server=redis;Password=p@sx"`, false},
		{"trailing text", conn, `"Server=redis;Password=p@ss!"`, false},
		{"short", conn, `"Server=redis;Password="`, false},
		{"not a string", conn, `["Server=redis;Password=p@ss"]`, false},
		{"string and integer", hostPort, `"redis:6379"`, true},
		{"format boolean", model.BodySlot{Render: model.RenderFormat, Parts: []model.SlotPart{textPart("tls="), dbRef("/tls")}}, `"tls=True"`, true},
		{"concat float", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart("r="), dbRef("/ratio")}}, `"r=1.5"`, false},
		{"format object", model.BodySlot{Render: model.RenderFormat, Parts: []model.SlotPart{textPart("o="), dbRef("/o")}}, `"o={'z':'O'Brien','a':false}"`, true},
		{"empty text concat", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart(""), dbRef("/host"), dbRef("/name")}}, `"redisname"`, true},
		{"missing output", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart("x"), dbRef("/missing")}}, `"x"`, false},
		{"arrays", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), listRef("/b")}}, `[[2,1],null,{},[4],3]`, true},
		{"arrays reordered", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), listRef("/b")}}, `[[2,1],null,{},3,[4]]`, false},
		{"arrays short", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), listRef("/b")}}, `[[2,1],null,{},[4]]`, false},
		{"arrays long", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), listRef("/b")}}, `[[2,1],null,{},[4],3,3]`, false},
		{"arrays as a string", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), listRef("/b")}}, `"[[2,1],null,{},[4],3]"`, false},
		{"empty arrays", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{listRef("/e"), listRef("/e")}}, `[]`, true},
		{"array then string", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), dbRef("/s")}}, `[[2,1],null,{},"str"]`, false},
		{"text forces string mode", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart(""), dbRef("/a"), listRef("/b")}}, `[[2,1],null,{},[4],3]`, false},
		{"whole secret", model.BodySlot{Source: "list", Action: "listSecrets", Output: "/password"}, `"p@ss"`, true},
		{"whole secret mismatch", model.BodySlot{Source: "list", Action: "listSecrets", Output: "/password"}, `"p@sx"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			slot := tc.slot
			slot.Path = "/v"
			err := checkSlots(t.Context(), model.ApprovedBody{Slots: []model.BodySlot{slot}}, []byte(`{"v":`+tc.value+`}`),
				pinnedEvidence([]model.BodySlot{slot}, responses))
			if tc.ok {
				require.NoError(t, err)
				return
			}
			slotErr, ok := errors.AsType[*slotEvidenceError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, "/v", slotErr.Path)
			require.NotContains(t, err.Error(), "p@ss")
		})
	}
}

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

func TestValidBodySlotsCombined(t *testing.T) {
	t.Parallel()
	const src = "/planes/radius/local/resourceGroups/dev/providers/Applications.Core/containers/db"
	bodies := []model.ApprovedBody{{Method: http.MethodPut, Target: src}}
	ref := model.SlotPart{Source: src, Output: "/properties/host"}
	text := func(s string) model.SlotPart { return model.SlotPart{Text: s} }
	many := make([]model.SlotPart, model.MaxSlotParts+1)
	for i := range many {
		many[i] = ref
	}
	tests := map[string]struct {
		slot model.BodySlot
		ok   bool
	}{
		"format":                  {model.BodySlot{Parts: []model.SlotPart{ref, text(":"), ref}, Render: model.RenderFormat}, true},
		"concat empty text":       {model.BodySlot{Parts: []model.SlotPart{text(""), ref}, Render: model.RenderConcat}, true},
		"format empty text":       {model.BodySlot{Parts: []model.SlotPart{text(""), ref}, Render: model.RenderFormat}, false},
		"secret list ref":         {model.BodySlot{Parts: []model.SlotPart{{Source: src, Action: "listSecrets", Output: "/password"}}, Render: model.RenderConcat}, true},
		"no render":               {model.BodySlot{Parts: []model.SlotPart{ref}}, false},
		"whole value with render": {model.BodySlot{Source: src, Output: "/properties/host", Render: model.RenderFormat}, false},
		"no ref":                  {model.BodySlot{Parts: []model.SlotPart{text("a")}, Render: model.RenderFormat}, false},
		"too many parts":          {model.BodySlot{Parts: many, Render: model.RenderFormat}, false},
		"text and ref":            {model.BodySlot{Parts: []model.SlotPart{{Text: "a", Source: src, Output: "/x"}}, Render: model.RenderFormat}, false},
		"unwritten source":        {model.BodySlot{Parts: []model.SlotPart{{Source: src + "x", Output: "/x"}}, Render: model.RenderFormat}, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tt.slot.Path = "/properties/url"
			err := validBodySlots(model.ApprovedBody{Slots: []model.BodySlot{tt.slot}}, bodies)
			require.Equal(t, tt.ok, err == nil, "%v", err)
		})
	}
}
