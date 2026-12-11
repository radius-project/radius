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
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	pt "github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
	"github.com/stretchr/testify/require"
)

const (
	pfSecretMap   = "/planes/kubernetes/local/namespaces/dev-app/providers/core/Secret/settings"
	configMapBody = `{"data":{"b.properties":"p=3\np=4","a.properties":"p=1\np=2"},"metadata":{"name":"settings"}}`
	configMapData = `{"a.properties":"p=1\np=2","b.properties":"p=3\np=4"}`
)

// kubernetesSlotted returns operations where a ConfigMap write with body
// configMap precedes a container write whose /properties/config is slot.
func kubernetesSlotted(source, configMap string, slot pt.RuntimeSlot, edit func(web, cm *pt.Operation)) func() []pt.Operation {
	return func() []pt.Operation {
		cm := kubernetesOp(preflight.KindWrite, source)
		if configMap != "" {
			cm = cm.WithBody(configMap)
		}
		web := pt.Op(preflight.KindWrite, pfContainer).WithBody(`{"properties":{"config":{"$runtime":true},"image":"x"}}`)
		slot.Path = "/properties/config"
		if slot.Source == "cm" {
			slot.Source = cm.OperationID
		}
		for i := range slot.Parts {
			if slot.Parts[i].Source == "cm" {
				slot.Parts[i].Source = cm.OperationID
			}
		}
		web.Body.RuntimeSlots = []pt.RuntimeSlot{slot}
		web.DependsOn = []string{cm.OperationID}
		if edit != nil {
			edit(&web, &cm)
		}
		return []pt.Operation{cm, web}
	}
}

func expandKubernetesSlot(t *testing.T, ops func() []pt.Operation) (DeploymentPlan, error) {
	t.Helper()
	return pfResolver(t, pfEngine(t, ops, nil), time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
}

// A body value the engine takes from a Kubernetes write it depends on is
// approved as the value the write's concrete preflight body holds, so the
// approved digest pins it and the plan has no slot for it: UCP never sees a
// Kubernetes response to check a run-time value against.
func TestPreflightKubernetesSlotsInline(t *testing.T) {
	t.Parallel()
	rendered, err := json.Marshal(configMapData)
	require.NoError(t, err)
	for name, test := range map[string]struct {
		slot  pt.RuntimeSlot
		value string
	}{
		"whole value": {slot: pt.RuntimeSlot{Source: "cm", Output: "/data"}, value: configMapData},
		"string()":    {slot: pt.RuntimeSlot{Parts: []pt.SlotPart{{Source: "cm", Output: "/data"}}, Render: model.RenderString}, value: string(rendered)},
		"scalar":      {slot: pt.RuntimeSlot{Source: "cm", Output: "/data/a.properties"}, value: `"p=1\np=2"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan, err := expandKubernetesSlot(t, kubernetesSlotted(pfConfigMap, configMapBody, test.slot, nil))
			require.NoError(t, err)
			i := slices.IndexFunc(plan.Bodies, func(b model.ApprovedBody) bool { return b.Target == pfContainer })
			require.GreaterOrEqual(t, i, 0)
			want, _, _, err := preflight.PinSlotBody([]byte(`{"properties":{"config":` + test.value + `,"image":"x"}}`))
			require.NoError(t, err)
			require.Equal(t, want, plan.Bodies[i].Digest)
			require.Empty(t, plan.Bodies[i].Slots)
		})
	}
}

// A value from a Kubernetes write that UCP cannot pin exactly from the
// write's concrete body is denied.
func TestPreflightKubernetesSlotsDenied(t *testing.T) {
	t.Parallel()
	whole := pt.RuntimeSlot{Source: "cm", Output: "/data"}
	for name, test := range map[string]struct {
		source, body string
		slot         pt.RuntimeSlot
		edit         func(web, cm *pt.Operation)
	}{
		"a Secret":             {source: pfSecretMap, body: configMapBody, slot: whole},
		"a secure output":      {source: pfConfigMap, body: `{"data":{"k":{"$secure":true}}}`, slot: whole},
		"a missing output":     {source: pfConfigMap, body: configMapBody, slot: pt.RuntimeSlot{Source: "cm", Output: "/missing"}},
		"a write without body": {source: pfConfigMap, slot: whole},
		"a source with runtime values": {source: pfConfigMap, body: `{"data":{"k":{"$runtime":true}}}`, slot: whole, edit: func(web, cm *pt.Operation) {
			cm.Body.RuntimeSlots = []pt.RuntimeSlot{{Path: "/data/k", Source: web.OperationID, Output: "/properties/host"}}
		}},
		"a format slot": {source: pfConfigMap, body: configMapBody, slot: pt.RuntimeSlot{
			Parts: []pt.SlotPart{{Text: "cfg="}, {Source: "cm", Output: "/data"}}, Render: model.RenderFormat,
		}},
		"a concat slot": {source: pfConfigMap, body: configMapBody, slot: pt.RuntimeSlot{
			Parts: []pt.SlotPart{{Source: "cm", Output: "/data/a.properties"}}, Render: model.RenderConcat,
		}},
		"string() of a scalar": {source: pfConfigMap, body: configMapBody, slot: pt.RuntimeSlot{
			Parts: []pt.SlotPart{{Source: "cm", Output: "/data/a.properties"}}, Render: model.RenderString,
		}},
		"not a dependency": {source: pfConfigMap, body: configMapBody, slot: whole, edit: func(web, _ *pt.Operation) {
			web.DependsOn = []string{}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := expandKubernetesSlot(t, kubernetesSlotted(test.source, test.body, test.slot, test.edit))
			require.ErrorIs(t, err, ErrRuntimeSlot)
		})
	}
}

// The callback must send exactly the value the approval inlined from the
// Kubernetes write's body: any other rendering or value is denied.
func TestCallbackKubernetesSlotValue(t *testing.T) {
	// The decoder reports a body's content canonical, with keys sorted, as
	// the Kubernetes API returns a ConfigMap's data.
	cmContent, err := preflight.Canonical([]byte(configMapBody))
	require.NoError(t, err)
	cm := preflight.Operation{OperationID: "cm", Kind: preflight.KindWrite, ID: str(pfConfigMap), Method: str(http.MethodPut), Body: &preflight.Body{Content: cmContent}}
	content, err := preflight.Canonical([]byte(webBody(`{"$runtime":true}`)))
	require.NoError(t, err)
	digest, secure, _, err := preflight.PinSlotBody(content)
	require.NoError(t, err)
	web := preflight.Operation{OperationID: "web", Kind: preflight.KindWrite, ID: str(authorityTarget), Method: str(http.MethodPut), DependsOn: []string{"cm"},
		Body: &preflight.Body{Content: content, Digest: digest, SecurePaths: secure, RuntimeSlots: []preflight.RuntimeSlot{
			{Path: "/properties/url", Parts: []preflight.SlotPart{{Source: "cm", Output: "/data"}}, Render: model.RenderString},
		}}}
	body, err := inlineKubernetesSlots(web, map[string]preflight.Operation{"cm": cm, "web": web})
	require.NoError(t, err)
	require.Empty(t, body.RuntimeSlots)

	h := newContractHarness(t)
	h.f.checkBodies = true
	h.f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}}
	h.f.plan.Bodies = []model.ApprovedBody{{Method: http.MethodPut, Target: authorityTarget, Digest: body.Digest}}
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)

	quoted := func(s string) string {
		out, err := json.Marshal(s)
		require.NoError(t, err)
		return string(out)
	}
	for name, value := range map[string]string{
		"the object itself": configMapData,
		"another order":     quoted(`{"b.properties":"p=3\np=4","a.properties":"p=1\np=2"}`),
		"another value":     quoted(`{"a.properties":"p=1","b.properties":"p=3\np=4"}`),
		"format()":          quoted(`{'a.properties':'p=1\np=2','b.properties':'p=3\np=4'}`),
	} {
		require.NotEmpty(t, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(value), recordingTransport{}), name)
	}
	require.Empty(t, h.call(t, anchor, http.MethodPut, authorityTarget, webBody(quoted(configMapData)), recordingTransport{}))
}
