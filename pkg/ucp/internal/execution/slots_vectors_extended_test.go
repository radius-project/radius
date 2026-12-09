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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/stretchr/testify/require"
)

// deRenderedVectors is deployment engine #746's
// tests/DeploymentEngine.FunctionalTests/Datasets/ucp-rendered-slot-vectors.json
// at 44e2e7ce: preflight reports with combined and secret runtime slots, and
// the values the engine dispatched for them. Shared request defaults are
// factored losslessly; reports, digests and dispatched values are unchanged.
type deRenderedVectors struct {
	DeploymentID    string          `json:"deploymentId"`
	RequestDefaults json.RawMessage `json:"requestDefaults"`
	Reports         []struct {
		Name               string          `json:"name"`
		Request            json.RawMessage `json:"request"`
		Report             json.RawMessage `json:"report"`
		ConsumerBodyDigest string          `json:"consumerBodyDigest"`
		ExpectedDecode     string          `json:"expectedDecode"`
	} `json:"reports"`
	RenderingCases []struct {
		Name                 string  `json:"name"`
		Report               string  `json:"report"`
		SourcePropertiesJSON string  `json:"sourcePropertiesJson"`
		ConsumerValueJSON    *string `json:"consumerValueJson"`
		Decision             string  `json:"decision"`
	} `json:"renderingCases"`
	ActionCases []struct {
		Report             string                     `json:"report"`
		Decision           string                     `json:"decision"`
		SourceResponses    map[string]json.RawMessage `json:"sourceResponses"`
		ConsumerProperties map[string]json.RawMessage `json:"consumerProperties"`
	} `json:"actionCases"`
}

// vectorRequest expands fixture-only defaults, recursively merging objects.
// Explicit case values (including null and arrays) replace defaults. RawMessage
// preserves numeric lexemes; expected engine reports never pass through here.
func vectorRequest(t *testing.T, defaults, request json.RawMessage) json.RawMessage {
	t.Helper()
	var base, overrides map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(defaults, &base))
	require.NoError(t, json.Unmarshal(request, &overrides))
	for name, value := range overrides {
		if strings.HasPrefix(strings.TrimSpace(string(base[name])), "{") &&
			strings.HasPrefix(strings.TrimSpace(string(value)), "{") {
			value = vectorRequest(t, base[name], value)
		}
		base[name] = value
	}
	data, err := json.Marshal(base)
	require.NoError(t, err)
	return data
}

func TestVectorRequest(t *testing.T) {
	t.Parallel()
	defaults := json.RawMessage(`{"template":{"number":1.50,"version":"old","array":[1,2],"optional":{"value":true}},"parameters":{}}`)
	request := json.RawMessage(`{"template":{"version":"new","array":[3],"optional":null}}`)
	got := vectorRequest(t, defaults, request)
	require.JSONEq(t, `{"template":{"number":1.50,"version":"new","array":[3],"optional":null},"parameters":{}}`, string(got))
	require.Contains(t, string(got), `"number":1.50`, "input digests preserve numeric lexemes")
}

// renderedVectorReport is a decoded report's consumer: its approved slots,
// the operation IDs of their sources, and its masked body.
type renderedVectorReport struct {
	slots   []model.BodySlot
	sources map[model.SlotRef]string
	content []byte
}

// vectorEvidence pins evidence for slots from responses, keyed by the
// operation ID of each source, as the callback finalizers do: a list
// action's outputs are keyed digests, any other output a public digest.
func vectorEvidence(r renderedVectorReport, responses map[string][]byte) outputEvidence {
	bodies := []model.ApprovedBody{{Slots: r.slots}}
	type pin struct {
		digests []model.OutputDigest
		opID    string
	}
	pinned := map[model.SlotRef]pin{}
	for _, slot := range r.slots {
		for _, ref := range slot.Refs() {
			key := model.SlotRef{Source: ref.Source, Action: ref.Action}
			if _, ok := pinned[key]; ok {
				continue
			}
			opID := r.sources[key]
			outputs := bodyOutputs(bodies, func(o model.SlotRef) bool { return o.Source == ref.Source && o.Action == ref.Action })
			seal := func(string) func(kind, value []byte) string { return publicDigest }
			if ref.Secret() {
				seal = func(output string) func(kind, value []byte) string {
					return secretSeal(testSlotKey, "rec", opID, output)
				}
			}
			pinned[key] = pin{digests: outputDigests(responses[opID], outputs, seal), opID: opID}
		}
	}
	return func(_ context.Context, ref model.SlotRef) (slotEvidence, bool, error) {
		p := pinned[model.SlotRef{Source: ref.Source, Action: ref.Action}]
		seal := publicDigest
		if ref.Secret() {
			seal = secretSeal(testSlotKey, "rec", p.opID, ref.Output)
		}
		return lookupEvidence(p.digests, ref.Output, seal)
	}
}

// vectorBody returns content with the value at each of the top-level
// properties of values replaced.
func vectorBody(t *testing.T, content []byte, values map[string]json.RawMessage) []byte {
	t.Helper()
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(content, &body))
	var properties map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body["properties"], &properties))
	for name, value := range values {
		_, ok := properties[name]
		require.True(t, ok, name)
		properties[name] = value
	}
	raw, err := json.Marshal(properties)
	require.NoError(t, err)
	body["properties"] = raw
	out, err := json.Marshal(body)
	require.NoError(t, err)
	return out
}

// The engine's combined and secret runtime slot reports decode strictly, and
// UCP accepts exactly the values the engine labels accepted: each value it
// dispatched is checked against evidence pinned from the source's response,
// with the denial naming only the slot's path. Where the engine dispatched
// no value, no value can match, because a mismatched output type has no
// evidence to match. A value whose nested date the engine reformatted is
// denied, since UCP renders the response's text as it is.
func TestDeploymentEngineRenderedSlotVectors(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("preflight/testdata/de_rendered_slot_vectors.json")
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	require.Equal(t, "1b5a5f5d1ae2be0e92a07f3d689d84f1383bfde941d402a9bd86d0e1c43f12d2", hex.EncodeToString(sum[:]), "pins the losslessly factored engine fixture")
	var vectors deRenderedVectors
	require.NoError(t, json.Unmarshal(data, &vectors))
	require.Len(t, vectors.Reports, 8)
	require.Len(t, vectors.RenderingCases, 35)
	require.Len(t, vectors.ActionCases, 2)

	reports := map[string]renderedVectorReport{}
	for _, v := range vectors.Reports {
		require.Equal(t, "expected-accept", v.ExpectedDecode, v.Name)
		input, err := preflight.ParseInput(vectorRequest(t, vectors.RequestDefaults, v.Request))
		require.NoError(t, err, v.Name)
		result, err := preflight.DecodeResult(v.Report)
		require.NoError(t, err, v.Name)
		require.Equal(t, input.Digest, result.InputDigest, v.Name)
		require.True(t, result.Complete, v.Name)
		require.Equal(t, vectors.DeploymentID, result.Deployment.ID, v.Name)

		level := map[string]preflight.Operation{}
		for _, op := range result.Deployment.Operations {
			level[op.OperationID] = op
		}
		sources := map[model.SlotRef]string{}
		for _, op := range result.Deployment.Operations {
			if op.ID == nil {
				continue
			}
			key := model.SlotRef{Source: *op.ID}
			if op.Kind == preflight.KindAction {
				key.Action = *op.ActionName
			}
			sources[key] = op.OperationID
		}
		var consumer *preflight.Operation
		for _, op := range result.Deployment.Operations {
			if op.Body == nil {
				continue
			}
			slots, err := bodySlots(op, level)
			require.NoError(t, err, v.Name)
			if slots == nil {
				continue
			}
			require.Nil(t, consumer, v.Name)
			consumer = &op
			reports[v.Name] = renderedVectorReport{slots: slots, sources: sources, content: op.Body.Content}
		}
		require.NotNil(t, consumer, v.Name)
		require.Equal(t, v.ConsumerBodyDigest, consumer.Body.Digest, v.Name)
		require.Empty(t, consumer.Body.SecurePaths, v.Name)
	}

	check := func(t *testing.T, r renderedVectorReport, responses map[string][]byte, values map[string]json.RawMessage, accept bool) {
		t.Helper()
		err := checkSlots(t.Context(), model.ApprovedBody{Slots: r.slots}, vectorBody(t, r.content, values), vectorEvidence(r, responses))
		if accept {
			require.NoError(t, err)
			return
		}
		var slotErr *slotEvidenceError
		require.ErrorAs(t, err, &slotErr)
		require.Equal(t, `runtime slot "/properties/url" evidence missing or mismatched`, err.Error())
	}

	for _, v := range vectors.RenderingCases {
		t.Run("rendering/"+v.Name, func(t *testing.T) {
			t.Parallel()
			r, ok := reports[v.Report]
			require.True(t, ok)
			require.Len(t, r.slots, 1)
			require.Equal(t, "/properties/url", r.slots[0].Path)
			response := []byte(`{"properties":` + v.SourcePropertiesJSON + `}`)
			responses := map[string][]byte{}
			for _, id := range r.sources {
				responses[id] = response
			}
			accept := v.Decision == "expected-accept"
			require.True(t, accept || v.Decision == "expected-deny")
			if v.ConsumerValueJSON != nil {
				check(t, r, responses, map[string]json.RawMessage{"url": json.RawMessage(*v.ConsumerValueJSON)}, accept)
				return
			}
			require.False(t, accept, "the engine dispatches every accepted value")
			// The engine sent nothing, so try what a renderer that ignored
			// the output's type might send: the outputs' format renderings or
			// JSON joined as a string, and their values joined as an array.
			var props map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(v.SourcePropertiesJSON), &props))
			var text strings.Builder
			var items []json.RawMessage
			for _, part := range r.slots[0].Parts {
				if !part.Ref() {
					text.WriteString(part.Text)
					continue
				}
				value := props[strings.TrimPrefix(part.Output, "/properties/")]
				rendered, err := preflight.SlotValues([]byte(`{"v":`+string(value)+`}`), []string{"/v"})
				if err == nil && rendered[0] != nil {
					if s, ok := rendered[0].Renderings[model.RenderFormat]; ok {
						text.WriteString(s)
					} else {
						text.Write(value)
					}
				}
				var array []json.RawMessage
				if json.Unmarshal(value, &array) == nil {
					items = append(items, array...)
				} else {
					items = append(items, value)
				}
			}
			str, err := json.Marshal(text.String())
			require.NoError(t, err)
			check(t, r, responses, map[string]json.RawMessage{"url": str}, false)
			if items == nil {
				items = []json.RawMessage{}
			}
			arr, err := json.Marshal(items)
			require.NoError(t, err)
			check(t, r, responses, map[string]json.RawMessage{"url": arr}, false)
		})
	}

	for _, v := range vectors.ActionCases {
		t.Run("action/"+v.Report, func(t *testing.T) {
			t.Parallel()
			r, ok := reports[v.Report]
			require.True(t, ok)
			require.Equal(t, "expected-accept", v.Decision)
			responses := map[string][]byte{}
			for id, response := range v.SourceResponses {
				responses[id] = response
			}
			require.True(t, slices.ContainsFunc(r.slots, func(slot model.BodySlot) bool {
				return slices.ContainsFunc(slot.Refs(), model.SlotRef.Secret)
			}), "the case reads a list action")
			check(t, r, responses, v.ConsumerProperties, true)

			// Each slot denies a value that differs from the dispatched one
			// in its last byte, naming only its path.
			for _, slot := range r.slots {
				name := strings.TrimPrefix(slot.Path, "/properties/")
				var s string
				require.NoError(t, json.Unmarshal(v.ConsumerProperties[name], &s))
				altered, err := json.Marshal(s[:len(s)-1] + "?")
				require.NoError(t, err)
				values := map[string]json.RawMessage{}
				for k, val := range v.ConsumerProperties {
					values[k] = val
				}
				values[name] = altered
				err = checkSlots(t.Context(), model.ApprovedBody{Slots: r.slots}, vectorBody(t, r.content, values), vectorEvidence(r, responses))
				var slotErr *slotEvidenceError
				require.True(t, errors.As(err, &slotErr), slot.Path)
				require.Equal(t, `runtime slot "`+slot.Path+`" evidence missing or mismatched`, err.Error())
				require.NotContains(t, err.Error(), "synthetic-fixture-value")
			}
		})
	}
}
