// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
)

// A combined runtime slot has exactly parts and a render mode. Each part is
// exactly literal text or an operation's output. The decoder rejects any
// other shape, so each combined value has one form.
func TestDecodeResultCombinedSlots(t *testing.T) {
	t.Parallel()
	ref := func(source, output string) map[string]any { return map[string]any{"source": source, "output": output} }
	text := func(s string) map[string]any { return map[string]any{"text": s} }
	combined := func(render string, parts ...map[string]any) map[string]any {
		items := make([]any, len(parts))
		for i, p := range parts {
			items[i] = p
		}
		slot := map[string]any{"path": "/properties/url", "parts": items}
		if render != "" {
			slot["render"] = render
		}
		return slot
	}
	decode := func(slots ...map[string]any) ([]preflight.RuntimeSlot, error) {
		r := result(t, preflighttest.Op(preflight.KindWrite, container))
		withSlots(operation(r)["body"].(map[string]any), slots...)
		decoded, err := preflight.DecodeResult(marshal(t, reseal(t, r)))
		if err != nil {
			return nil, err
		}
		return decoded.Deployment.Operations[0].Body.RuntimeSlots, nil
	}

	slots, err := decode(combined("format", text("Server="), ref("db", "/properties/host"), text(";Password="), ref("list", "/password")))
	require.NoError(t, err)
	require.Equal(t, []preflight.RuntimeSlot{{Path: "/properties/url", Render: "format", Parts: []preflight.SlotPart{
		{Text: "Server="}, {Source: "db", Output: "/properties/host"}, {Text: ";Password="}, {Source: "list", Output: "/password"},
	}}}, slots)
	slots, err = decode(combined("string", ref("cm", "/data")))
	require.NoError(t, err)
	require.Equal(t, []preflight.RuntimeSlot{{Path: "/properties/url", Render: "string", Parts: []preflight.SlotPart{{Source: "cm", Output: "/data"}}}}, slots)
	slots, err = decode(combined("concat", text(""), ref("db", "/a"), ref("db", "/b")))
	require.NoError(t, err, "empty text is valid in concat mode")
	require.Equal(t, []preflight.SlotPart{{}, {Source: "db", Output: "/a"}, {Source: "db", Output: "/b"}}, slots[0].Parts)
	maxParts := make([]map[string]any, model.MaxSlotParts)
	for i := range maxParts {
		maxParts[i] = ref("db", "/a")
	}
	_, err = decode(combined("concat", maxParts...))
	require.NoError(t, err)

	tooMany := append(maxParts, ref("db", "/a"))
	tooManyRefs := make([]map[string]any, 0, model.MaxBodySlots/model.MaxSlotParts+1)
	for range model.MaxBodySlots/model.MaxSlotParts + 1 {
		tooManyRefs = append(tooManyRefs, combined("concat", maxParts...))
	}
	for name, slot := range map[string]map[string]any{
		"no render":            combined("", ref("db", "/a")),
		"unknown render":       combined("join", ref("db", "/a")),
		"render not a string":  {"path": "/properties/url", "parts": []any{ref("db", "/a")}, "render": 1},
		"whole value render":   {"path": "/properties/url", "source": "db", "output": "/a", "render": "format"},
		"parts and source":     {"path": "/properties/url", "source": "db", "parts": []any{ref("db", "/a")}, "render": "format"},
		"unknown slot field":   {"path": "/properties/url", "parts": []any{ref("db", "/a")}, "render": "format", "x": 1},
		"null parts":           {"path": "/properties/url", "parts": nil, "render": "format"},
		"no ref":               combined("format", text("a")),
		"adjacent text":        combined("format", text("a"), text("b"), ref("db", "/a")),
		"empty text format":    combined("format", text(""), ref("db", "/a")),
		"too many parts":       combined("concat", tooMany...),
		"text and source":      combined("format", map[string]any{"text": "a", "source": "db", "output": "/a"}),
		"unknown part field":   combined("format", map[string]any{"source": "db", "output": "/a", "x": 1}),
		"empty part":           combined("format", map[string]any{}),
		"empty part source":    combined("format", ref("", "/a")),
		"text not a string":    combined("format", map[string]any{"text": 1}, ref("db", "/a")),
		"part not object":      {"path": "/properties/url", "parts": []any{"db"}, "render": "format"},
		"string with text":     combined("string", text("a"), ref("db", "/a")),
		"string with two refs": combined("string", ref("db", "/a"), ref("db", "/b")),
	} {
		_, err := decode(slot)
		require.Error(t, err, name)
	}
	r := result(t, preflighttest.Op(preflight.KindWrite, container))
	body := operation(r)["body"].(map[string]any)
	properties := map[string]any{}
	items := make([]any, len(tooManyRefs))
	for i, slot := range tooManyRefs {
		path := fmt.Sprintf("u%d", i)
		properties[path] = map[string]any{"$runtime": true}
		slot["path"] = "/properties/" + path
		items[i] = slot
	}
	body["content"] = map[string]any{"properties": properties}
	body["runtimeSlots"] = items
	_, err = preflight.DecodeResult(marshal(t, reseal(t, r)))
	require.Error(t, err, "a body reads at most model.MaxBodySlots outputs")
}

// deSlotVectors is deployment engine #746's
// tests/DeploymentEngine.FunctionalTests/Datasets/ucp-runtime-slot-vectors.json
// at 77e9c981, byte for byte: complete preflight reports whose consumer
// takes values from a source write's or a child deployment's output.
type deSlotVectors struct {
	DeploymentID string `json:"deploymentId"`
	Cases        []struct {
		Name               string          `json:"name"`
		Request            json.RawMessage `json:"request"`
		Report             json.RawMessage `json:"report"`
		ConsumerBodyDigest string          `json:"consumerBodyDigest"`
	} `json:"cases"`
}

// The engine's runtime slot reports decode strictly: the slots are sorted by
// their escaped JSON Pointers, each names the output exactly as the engine
// reported its key case, and each source is the operation the consumer
// depends on. The consumer's digest is the engine's.
func TestDeploymentEngineRuntimeSlotVectors(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/de_runtime_slot_vectors.json")
	require.NoError(t, err)
	require.Equal(t, "sha256:ef0c5a29cfaa9a6b03847ac9f65ec282bf8687cb02a22e94f064dc6ef2e27ce9", sha(string(data)), "the fixture is the engine's file unchanged")
	var vectors deSlotVectors
	require.NoError(t, json.Unmarshal(data, &vectors))

	const (
		source = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/applications/source"
		child  = "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/child"
	)
	want := map[string]struct {
		sourceKind string
		sourceID   string
		slots      []preflight.RuntimeSlot
	}{
		"resource-properties": {sourceKind: preflight.KindWrite, sourceID: source, slots: []preflight.RuntimeSlot{
			{Path: "/properties/a~1b~0/0", Output: "/properties/Host"},
			{Path: "/properties/url", Output: "/properties/host"},
		}},
		"module-output": {sourceKind: preflight.KindNestedDeployment, sourceID: child, slots: []preflight.RuntimeSlot{
			{Path: "/properties/url", Output: "/properties/outputs/endpoint/value"},
		}},
	}
	require.Len(t, vectors.Cases, len(want))
	for _, v := range vectors.Cases {
		t.Run(v.Name, func(t *testing.T) {
			t.Parallel()
			w, ok := want[v.Name]
			require.True(t, ok)
			input, err := preflight.ParseInput(v.Request)
			require.NoError(t, err)
			result, err := preflight.DecodeResult(v.Report)
			require.NoError(t, err)
			require.Equal(t, result.InputDigest, input.Digest)
			require.True(t, result.Complete)
			require.Equal(t, vectors.DeploymentID, result.Deployment.ID)

			ops := map[string]preflight.Operation{}
			for _, op := range result.Deployment.Operations {
				ops[op.OperationID] = op
			}
			var consumer preflight.Operation
			for _, op := range result.Deployment.Operations {
				if op.Body != nil && len(op.Body.RuntimeSlots) > 0 {
					consumer = op
				}
			}
			require.NotNil(t, consumer.Body)
			require.Len(t, consumer.DependsOn, 1)
			src := ops[consumer.DependsOn[0]]
			require.Equal(t, w.sourceKind, src.Kind)
			require.NotNil(t, src.ID)
			require.Equal(t, w.sourceID, *src.ID)
			require.Empty(t, src.Body.RuntimeSlots)
			require.Len(t, consumer.References, 1)
			require.Equal(t, preflight.ReferenceDependency, consumer.References[0].Kind)
			require.Equal(t, w.sourceID, *consumer.References[0].ID)

			slots := make([]preflight.RuntimeSlot, len(w.slots))
			for i, s := range w.slots {
				slots[i] = preflight.RuntimeSlot{Path: s.Path, Source: src.OperationID, Output: s.Output}
			}
			require.Equal(t, slots, consumer.Body.RuntimeSlots)
			require.Equal(t, v.ConsumerBodyDigest, consumer.Body.Digest)
			require.Empty(t, consumer.Body.SecurePaths)
		})
	}
}
