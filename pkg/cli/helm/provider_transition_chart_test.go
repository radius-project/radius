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

package helm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// The chart only renders the journal's target; it never executes a transition.
func TestProviderTransitionJournalConnectedRender(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, installed, selected, want string
		phase                           providerTransitionPhase
		edit                            func(*providerTransitionState, *unstructured.Unstructured)
	}{
		{name: "no journal", installed: "radius", selected: "external", want: "Helm cannot change the installed provider"},
		{name: "applying admits target", installed: "radius", selected: "external", phase: providerApplying},
		{name: "applying target is exact", installed: "radius", selected: "radius", phase: providerApplying, want: "selects provider external"},
		{name: "applying mode is exact", installed: "radius", selected: "external", phase: providerApplying,
			edit: func(s *providerTransitionState, _ *unstructured.Unstructured) { s.Plan.Mode = "dryRun" }, want: "in dryRun mode"},
		{name: "applying requires recorded source", installed: "external", selected: "radius", phase: providerApplying,
			edit: func(s *providerTransitionState, _ *unstructured.Unstructured) {
				s.Plan.Source, s.Plan.Target = "radius", "radius"
			},
			want: "Helm cannot change the installed provider"},
		{name: "stopping", installed: "radius", selected: "external", phase: providerStopping, want: "workloads are stopped"},
		{name: "recovering", installed: "radius", selected: "radius", phase: providerRecovering, want: "workloads are stopped"},
		{name: "verifying", installed: "external", selected: "external", phase: providerVerifying},
		{name: "complete", installed: "external", selected: "external", phase: providerComplete},
		{name: "complete allows a later mode change", installed: "external", selected: "external", phase: providerComplete,
			edit: func(s *providerTransitionState, _ *unstructured.Unstructured) { s.Plan.Mode = "dryRun" }},
		{name: "complete is no permission to revert", installed: "external", selected: "radius", phase: providerComplete, want: "Helm cannot change the installed provider"},
		{name: "reverted keeps source", installed: "radius", selected: "radius", phase: providerReverted},
		{name: "foreign journal", installed: "radius", selected: "external", phase: providerApplying,
			edit: func(_ *providerTransitionState, cm *unstructured.Unstructured) { cm.SetLabels(nil) }, want: "foreign or incomplete ownership"},
		{name: "other release", installed: "radius", selected: "external", phase: providerApplying,
			edit: func(s *providerTransitionState, _ *unstructured.Unstructured) { s.Plan.Namespace = "other" }, want: "another release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCertificateChartFixture(t)
			f.upgrade, f.revision = true, 2
			setValue(f.values, tc.selected, "global", "rbac", "tls", "provider")
			config := installedUCPConfig()
			annotations := config.GetAnnotations()
			annotations["radius.io/tls-provider"] = tc.installed
			config.SetAnnotations(annotations)
			f.objects = append(f.objects, config)
			if tc.phase != "" {
				state := providerStateFixture()
				state.Phase = tc.phase
				object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(providerJournalFixture(t))
				require.NoError(t, err)
				journal := &unstructured.Unstructured{Object: object}
				journal.SetAPIVersion("v1")
				journal.SetKind("ConfigMap")
				if tc.edit != nil {
					tc.edit(&state, journal)
				}
				data, err := json.Marshal(state)
				require.NoError(t, err)
				journal.Object["data"] = map[string]any{identityProviderStateKey: string(data)}
				f.objects = append(f.objects, journal)
			}
			rendered, err := f.renderChart(t)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.Contains(t, rendered["radius/templates/ucp/configmaps.yaml"], `radius.io/tls-provider: "`+tc.selected+`"`)
		})
	}
}
