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

package kubernetes

import (
	"context"
	"testing"

	"github.com/radius-project/radius/pkg/cli/helm"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/upgrade"
	"github.com/radius-project/radius/pkg/upgrade/preflight"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func transition(source, target string) upgrade.Transition {
	return upgrade.Transition{
		Source:    source,
		Target:    target,
		Reason:    "test transition",
		WriteMode: upgrade.WriteModeOnline,
		Evidence:  []upgrade.Evidence{{Kind: upgrade.EvidenceDesignAnalysis, Reference: "test"}},
	}
}

func Test_Run_PreflightOnlyPlansRoute(t *testing.T) {
	t.Parallel()

	twoStep := &upgrade.Contract{
		SchemaVersion: upgrade.ContractSchemaVersion,
		Transitions:   []upgrade.Transition{transition("0.62.0", "0.63.0"), transition("0.63.0", "0.64.0")},
	}

	tests := []struct {
		name string
		// installed and version are the installed release and the --version flag.
		installed, version string
		contract           *upgrade.Contract
		chart              string
		published          map[string]bool
		// checkedVersion is the chart version the cluster checks must use. Empty means that the checks must not run.
		checkedVersion string
		expectedError  string
		expectedLog    string
	}{
		{
			name:           "single step in the inventory",
			installed:      "0.62.0",
			version:        "0.63.0",
			published:      map[string]bool{"0.63.0": true},
			checkedVersion: "0.63.0",
			expectedLog:    "Upgrade route: %s (%d step(s))",
		},
		{
			name:           "bridge: cluster checks use the first step",
			installed:      "0.62.0",
			version:        "0.64.0",
			contract:       twoStep,
			published:      map[string]bool{"0.63.0": true, "0.64.0": true},
			checkedVersion: "0.63.0",
			expectedLog:    "Cluster checks below run for step 1 only (%s to %s).",
		},
		{
			name:          "missing bridge release",
			installed:     "0.62.0",
			version:       "0.64.0",
			contract:      twoStep,
			published:     map[string]bool{"0.64.0": true},
			expectedError: "no validated upgrade route",
		},
		{
			name:          "no route and the single-step rule rejects the target",
			installed:     "0.62.0",
			version:       "0.65.0",
			contract:      twoStep,
			published:     map[string]bool{"0.65.0": true},
			expectedError: "no validated upgrade route",
		},
		{
			name:           "no route but the single-step rule accepts the target",
			installed:      "0.50.0",
			version:        "0.51.0",
			checkedVersion: "0.51.0",
			expectedLog:    "No validated route is in the upgrade compatibility inventory for %s to %s. Only the single-step version check applies.",
		},
		{
			name:          "a local chart cannot be used with more than one step",
			installed:     "0.62.0",
			version:       "0.64.0",
			contract:      twoStep,
			chart:         "/path/to/chart",
			published:     map[string]bool{"0.63.0": true},
			expectedError: "--chart cannot be used",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mockHelm := helm.NewMockInterface(gomock.NewController(t))
			mockHelm.EXPECT().CheckRadiusInstall("ctx").
				Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: tc.installed}, nil)
			mockHelm.EXPECT().RadiusChartAvailable(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, release string) (bool, error) {
					return tc.published[release], nil
				}).AnyTimes()

			var certificateVersion string
			versionChecks := 0
			if tc.checkedVersion != "" {
				mockHelm.EXPECT().CheckRadiusCertificates(gomock.Any(), gomock.Any(), "ctx").
					DoAndReturn(func(_ context.Context, options helm.ClusterOptions, _ string) error {
						certificateVersion = options.Radius.ChartVersion
						return nil
					}).Times(1)
			}
			// UpgradeRadius has no expected call, so any call fails the test: --preflight-only must not upgrade.

			out := &output.MockOutput{}
			runner := &Runner{
				Helm:          mockHelm,
				Output:        out,
				KubeContext:   "ctx",
				Version:       tc.version,
				Chart:         tc.chart,
				PreflightOnly: true,
				contract:      tc.contract,
				runChecks: func(ctx context.Context, checks []preflight.PreflightCheck) error {
					for _, check := range checks {
						if versionCheck, ok := check.(*preflight.VersionCompatibilityCheck); ok {
							// The check must accept the first step. It would reject the whole route as a skip.
							valid, message, err := versionCheck.Run(ctx)
							require.NoError(t, err)
							require.True(t, valid, message)
							versionChecks++
						}
					}
					return nil
				},
			}

			err := runner.Run(t.Context())
			if tc.expectedError != "" {
				require.ErrorContains(t, err, tc.expectedError)
				require.Empty(t, certificateVersion, "cluster checks must not run when the route is rejected")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.checkedVersion, certificateVersion)
			require.Equal(t, 1, versionChecks)
			requireLogged(t, out, tc.expectedLog)
		})
	}
}

func requireLogged(t *testing.T, out *output.MockOutput, format string) {
	t.Helper()
	for _, w := range out.Writes {
		if log, ok := w.(output.LogOutput); ok && log.Format == format {
			return
		}
	}
	require.Failf(t, "log line not found", "expected a log line with format %q", format)
}
