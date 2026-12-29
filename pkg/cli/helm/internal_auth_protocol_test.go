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
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
)

// preProtocolChart returns the repository chart without the internal authentication protocol declaration.
func preProtocolChart(t *testing.T) *chart.Chart {
	t.Helper()
	c := certificateTestChart(t)
	delete(c.Metadata.Annotations, internalAuthProtocolAnnotation)
	return c
}

// protocolMetadata returns fixture chart metadata that declares the internal authentication protocol.
func protocolMetadata(name, version string) *chart.Metadata {
	return &chart.Metadata{Name: name, Version: version, Annotations: map[string]string{internalAuthProtocolAnnotation: internalAuthProtocolVersion}}
}

func TestCheckInternalAuthProtocol(t *testing.T) {
	const missing = "does not declare internal authentication protocol v1"
	supported := certificateTestChart(t)
	unsupported := &chart.Chart{Metadata: &chart.Metadata{}, Values: supported.Values}
	future := &chart.Chart{Metadata: &chart.Metadata{Annotations: map[string]string{internalAuthProtocolAnnotation: "2"}}}
	for _, tc := range []struct {
		name             string
		deployed, target authz.Mode
		chart            *chart.Chart
		values           map[string]any
		wantErr          string
		wantUnverifiedDE bool
	}{
		{name: "off to off keeps any chart and overrides", deployed: authz.ModeOff, target: authz.ModeOff, chart: unsupported, values: map[string]any{"ucp": map[string]any{"image": "example.com/ucpd", "tag": "old"}}},
		{name: "enabling dryRun needs the protocol", deployed: authz.ModeOff, target: authz.ModeDryRun, chart: unsupported, wantErr: missing},
		{name: "enabling enforce needs the exact protocol version", deployed: authz.ModeOff, target: authz.ModeEnforce, chart: future, wantErr: missing},
		{name: "missing chart metadata is unsupported", deployed: authz.ModeOff, target: authz.ModeEnforce, chart: &chart.Chart{}, wantErr: missing},
		{name: "disabling from enforce still needs the protocol", deployed: authz.ModeEnforce, target: authz.ModeOff, chart: unsupported, wantErr: missing},
		{name: "protocol chart enables enforce", deployed: authz.ModeOff, target: authz.ModeEnforce},
		{name: "global registry and tag select the chart's images", deployed: authz.ModeDryRun, target: authz.ModeEnforce, values: map[string]any{"global": map[string]any{"imageRegistry": "radius-registry:5000", "imageTag": "pr-1"}}},
		{name: "participant tag override is refused", deployed: authz.ModeOff, target: authz.ModeDryRun, values: map[string]any{"rp": map[string]any{"tag": "0.40.0"}}, wantErr: "rp.image/rp.tag"},
		{name: "participant image override is refused", deployed: authz.ModeOff, target: authz.ModeEnforce, values: map[string]any{"dynamicrp": map[string]any{"image": "radius-registry:5000/dynamic-rp"}}, wantErr: "dynamicrp.image/dynamicrp.tag"},
		{name: "participant override is refused while disabling", deployed: authz.ModeEnforce, target: authz.ModeOff, values: map[string]any{"controller": map[string]any{"tag": "old"}}, wantErr: "controller.image/controller.tag"},
		{name: "engine override is an unverified pairing", deployed: authz.ModeOff, target: authz.ModeDryRun, values: map[string]any{"de": map[string]any{"image": "ghcr.io/radius-project/deployment-engine", "tag": "edge"}}, wantUnverifiedDE: true},
		{name: "engine override is not reported when disabling", deployed: authz.ModeEnforce, target: authz.ModeOff, values: map[string]any{"de": map[string]any{"tag": "edge"}}},
		{name: "non-participant overrides are allowed", deployed: authz.ModeOff, target: authz.ModeEnforce, values: map[string]any{"dashboard": map[string]any{"tag": "edge"}, "bicep": map[string]any{"image": "radius-registry:5000/bicep"}, "preupgrade": map[string]any{"tag": "pr-1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := tc.chart
			if selected == nil {
				selected = supported
			}
			values := resolveEffectiveChartValues(selected.Values, nil, tc.values)
			unverifiedDE, err := checkInternalAuthProtocol(tc.deployed, tc.target, selected, values)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantUnverifiedDE, unverifiedDE)
		})
	}
}

func modeValues(mode authz.Mode) map[string]any {
	config := map[string]any{}
	switch mode {
	case authz.ModeDryRun:
		setValue(config, true, "global", "rbac", "dryRun")
	case authz.ModeEnforce:
		setValue(config, true, "global", "rbac", "enabled")
	}
	return config
}

func internalAuthRevision(t *testing.T, revision int, version string, status releasecommon.Status, selected *chart.Chart, mode authz.Mode) *releasev1.Release {
	t.Helper()
	selected.Metadata.Version = version
	return &releasev1.Release{Name: radiusReleaseName, Namespace: "radius-system", Version: revision, Chart: selected, Config: modeValues(mode), Info: &releasev1.Info{Status: status}}
}

func TestInstallAndUpgradeRefusePreProtocolChartForActiveModes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		upgrade  bool
		deployed authz.Mode
		current  map[string]any
		wantErr  bool
	}{
		{name: "upgrade from enforce", upgrade: true, deployed: authz.ModeEnforce, current: map[string]any{}, wantErr: true},
		{name: "upgrade from dryRun while disabling", upgrade: true, deployed: authz.ModeDryRun, current: map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": false}}}, wantErr: true},
		{name: "upgrade off to off", upgrade: true, deployed: authz.ModeOff, current: map[string]any{}},
		{name: "install dryRun", current: modeValues(authz.ModeDryRun), wantErr: true},
		{name: "install enforce", current: modeValues(authz.ModeEnforce), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := NewDefaultClusterOptions()
			impl := &Impl{}
			if tc.upgrade {
				installed := internalAuthRevision(t, 1, "0.46.0", releasecommon.StatusDeployed, certificateTestChart(t), tc.deployed)
				h := NewMockHelmClient(gomock.NewController(t))
				h.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{installed}, nil)
				impl.Helm = h
				opts.RadiusReleaseChart, opts.RadiusReleaseValues = installed.Chart, installed.Config
			}
			_, _, _, err := impl.selectActionCertificates(t.Context(), &opts, preProtocolChart(t), nil, tc.current, "", tc.upgrade)
			if tc.wantErr {
				require.ErrorContains(t, err, "does not declare internal authentication protocol v1")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRollbackInternalAuthProtocol(t *testing.T) {
	for _, tc := range []struct {
		name             string
		deployed, target authz.Mode
		targetChart      func(*testing.T) *chart.Chart
		pending          bool
		command          string
		wantErr          string
	}{
		{name: "enforce to pre-protocol off revision", deployed: authz.ModeEnforce, target: authz.ModeOff, targetChart: preProtocolChart, command: "previous", wantErr: "does not declare internal authentication protocol v1"},
		{name: "off to pre-protocol dryRun revision", deployed: authz.ModeOff, target: authz.ModeDryRun, targetChart: preProtocolChart, command: "revision", wantErr: "does not declare internal authentication protocol v1"},
		{name: "pending revision while active", deployed: authz.ModeEnforce, target: authz.ModeEnforce, targetChart: certificateTestChart, pending: true, wantErr: "another operation is in progress"},
		{name: "protocol revision while active", deployed: authz.ModeEnforce, target: authz.ModeEnforce, targetChart: certificateTestChart},
		{name: "off to pre-protocol off revision", deployed: authz.ModeOff, target: authz.ModeOff, targetChart: preProtocolChart},
		{name: "pending off revision stays unchanged", deployed: authz.ModeOff, target: authz.ModeOff, targetChart: preProtocolChart, pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []*releasev1.Release{
				internalAuthRevision(t, 1, "0.45.0", releasecommon.StatusSuperseded, tc.targetChart(t), tc.target),
				internalAuthRevision(t, 2, "0.46.0", releasecommon.StatusDeployed, certificateTestChart(t), tc.deployed),
			}
			if tc.pending {
				history = append(history, internalAuthRevision(t, 3, "0.47.0", releasecommon.StatusPendingUpgrade, certificateTestChart(t), authz.ModeOff))
			}
			var err error
			if tc.command == "" {
				_, err = rollbackProviderMode(history, 1, "")
			} else {
				err = rollbackBeforeMutation(t, history, tc.command)
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRollbackPendingActivationStopsBeforeMutation(t *testing.T) {
	for _, form := range []string{"previous", "revision"} {
		for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce, "unreadable"} {
			t.Run(form+"/"+string(mode), func(t *testing.T) {
				target := internalAuthRevision(t, 1, "0.45.0", releasecommon.StatusSuperseded, preProtocolChart(t), authz.ModeOff)
				deployed := internalAuthRevision(t, 2, "0.46.0", releasecommon.StatusDeployed, certificateTestChart(t), authz.ModeOff)
				pending := internalAuthRevision(t, 3, "0.47.0", releasecommon.StatusPendingUpgrade, certificateTestChart(t), mode)
				if mode == "unreadable" {
					pending.Chart = nil
				}
				err := rollbackBeforeMutation(t, []*releasev1.Release{target, deployed, pending}, form)
				require.ErrorContains(t, err, "another operation is in progress")
			})
		}
	}
}

func rollbackBeforeMutation(t *testing.T, history []*releasev1.Release, form string) error {
	t.Helper()
	c := newStageCluster(t, nil, false)
	client := NewMockHelmClient(gomock.NewController(t))
	// Any dependency Helm call or RunHelmRollback is an unexpected call.
	client.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil)
	impl := c.impl(client)
	c.kube.ClearActions()
	c.dynamic.ClearActions()
	var err error
	if form == "previous" {
		err = impl.RollbackRadius(t.Context(), "test-context")
	} else {
		err = impl.RollbackRadiusToRevision(t.Context(), "test-context", 1)
	}
	require.Empty(t, c.clusterWrites(), "rollback preflight must stop before certificate or lease writes")
	return err
}
