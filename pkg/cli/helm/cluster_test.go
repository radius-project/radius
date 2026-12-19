/*
Copyright 2023 The Radius Authors.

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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	helm "helm.sh/helm/v4/pkg/action"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
)

func Test_Helm_InstallRadius(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	gatewayCalls := &defaultContourGatewayCalls{}
	impl := withoutUCPAPIService(&Impl{
		Helm:                           mockHelmClient,
		newRotationStore:               emptyRotationTestStore,
		configureDefaultContourGateway: gatewayCalls.configure,
		contourCluster:                 staticCRDs(),
	})
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()
	options.Radius.Reinstall = true // No history: expect install, never migrate or upgrade.

	// Mock Helm Pull
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			// Simulate downloading the chart to the temp dir
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), options.Contour.ReleaseName).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			// Simulate downloading the chart to the temp dir
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: contour\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	radiusRelease := &releasev1.Release{
		Name:  options.Radius.ReleaseName,
		Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.1.0"}},
	}
	contourRelease := &releasev1.Release{
		Name:  options.Contour.ReleaseName,
		Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.1.0"}},
	}

	// Mock Helm Get. Contour is checked before Radius is installed, and again when it is installed.
	mockHelmClient.EXPECT().RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").Return(nil, driver.ErrReleaseNotFound).Times(1)
	mockHelmClient.EXPECT().RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), "contour").Return(nil, driver.ErrReleaseNotFound).Times(2)

	// Mock Helm Install
	mockHelmClient.EXPECT().RunHelmInstall(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "radius", "radius-system", true, gomock.Any(), gomock.Nil()).Return(radiusRelease, nil).Times(1)
	var contourValues map[string]any
	mockHelmClient.EXPECT().RunHelmInstall(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "contour", "radius-system", false, gomock.Any(), gomock.Nil()).
		DoAndReturn(func(_ *helm.Configuration, _ *chart.Chart, vals map[string]any, _ string, _ string, _ bool, _ time.Duration, _ map[string]string) (*releasev1.Release, error) {
			contourValues = vals
			return contourRelease, nil
		}).Times(1)

	// Mock Helm Chart Load
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(newTestContourChart(), nil).Times(2)

	err := impl.InstallRadius(ctx, options, kubeContext)
	require.NoError(t, err)
	require.Equal(t, 1, gatewayCalls.configureCalls)
	require.Equal(t, kubeContext, gatewayCalls.kubeContext)

	// A cluster without Gateway API CRDs gets the CRDs from the Contour chart.
	require.Equal(t, true, nestedValue(contourValues, "gatewayAPI", "manageCRDs"))
}

func Test_Helm_UninstallRadius(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	gatewayCalls := &defaultContourGatewayCalls{}
	impl := &Impl{
		Helm:                        mockHelmClient,
		removeDefaultContourGateway: gatewayCalls.remove,
		newUCPAPIServerTrustClient:  uninstallTrustClient,
		newCertManagerDynamicClient: uninstallStageClient,
	}
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()
	options.Contour.Namespace = "contour-system"

	// Expect uninstall calls for Radius / Contour.
	for _, c := range []struct {
		releaseName string
		ns          string
	}{
		{options.Radius.ReleaseName, options.Radius.Namespace},
		{options.Contour.ReleaseName, options.Contour.Namespace},
	} {
		mockHelmClient.EXPECT().
			RunHelmUninstall(gomock.AssignableToTypeOf(&helm.Configuration{}), c.releaseName, c.ns, true).
			Return(&release.UninstallReleaseResponse{}, nil).
			Times(1)
	}

	// cert-manager is removed only when rad installed it; here it is not installed.
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), certManagerReleaseName).
		Return(nil, driver.ErrReleaseNotFound).
		Times(1)

	setupUninstallStore(t, impl)
	err := impl.UninstallRadius(ctx, options, kubeContext, CertManagerRelease{})
	require.NoError(t, err)
	require.Equal(t, 1, gatewayCalls.removeCalls)
	require.Equal(t, kubeContext, gatewayCalls.kubeContext)
}

func Test_Helm_UninstallRadius_ReleaseNotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{
		Helm:                        mockHelmClient,
		removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
		newUCPAPIServerTrustClient:  uninstallTrustClient,
		newCertManagerDynamicClient: uninstallStageClient,
	}
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	// Radius missing, other releases present.
	mockHelmClient.EXPECT().
		RunHelmUninstall(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Radius.ReleaseName, options.Radius.Namespace, true).
		Return(&release.UninstallReleaseResponse{}, driver.ErrReleaseNotFound).
		Times(1)

	for _, c := range []struct {
		releaseName string
		ns          string
	}{
		{options.Contour.ReleaseName, options.Contour.Namespace},
	} {
		mockHelmClient.EXPECT().
			RunHelmUninstall(gomock.AssignableToTypeOf(&helm.Configuration{}), c.releaseName, c.ns, true).
			Return(&release.UninstallReleaseResponse{}, nil).
			Times(1)
	}

	// cert-manager is removed only when rad installed it; here it is not installed.
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), certManagerReleaseName).
		Return(nil, driver.ErrReleaseNotFound).
		Times(1)

	setupUninstallStore(t, impl)
	err := impl.UninstallRadius(ctx, options, kubeContext, CertManagerRelease{})
	require.NoError(t, err) // ErrReleaseNotFound should be swallowed
}

func Test_Helm_InstallRadius_ReinstallWithoutObservedReleaseFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockHelmClient := NewMockHelmClient(ctrl)
	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient})
	options := NewDefaultClusterOptions()
	options.Contour.Disabled = true
	options.Radius.Reinstall = true

	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			require.NoError(t, os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644))
			return "Pulled", nil
		}).Times(1)
	existing := &releasev1.Release{Name: options.Radius.ReleaseName, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.1.0"}}}
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{Metadata: &chart.Metadata{Name: "radius", Version: "0.1.0"}}, nil).Times(1)
	mockHelmClient.EXPECT().RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").Return(existing, nil).Times(1)

	err := impl.InstallRadius(t.Context(), options, "test-context")
	require.ErrorContains(t, err, "was not reinstalled")
}

func Test_Helm_CheckRadiusInstall(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	// Helper to create a dummy release with the given version.
	newRel := func(name, ver string) *releasev1.Release {
		return &releasev1.Release{
			Name:  name,
			Chart: &chart.Chart{Metadata: &chart.Metadata{Version: ver, AppVersion: ver}},
		}
	}

	// Radius is installed, Contour not installed.
	radiusRelease := newRel(options.Radius.ReleaseName, "0.1.0")
	// Set the release status to deployed for the history check
	radiusRelease.Info = &releasev1.Info{Status: releasecommon.StatusDeployed}
	radiusRelease.Config = map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}

	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Radius.ReleaseName).
		Return(radiusRelease, nil).Times(1)
	// Mock the history call that happens when Radius is installed
	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Radius.ReleaseName).
		Return([]*releasev1.Release{radiusRelease}, nil).Times(1)
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(nil, driver.ErrReleaseNotFound).Times(1)

	state, err := impl.CheckRadiusInstall(kubeContext)
	require.NoError(t, err)
	require.True(t, state.RadiusInstalled)
	require.False(t, state.ContourInstalled)
	require.Equal(t, "0.1.0", state.RadiusVersion)
	require.Equal(t, "", state.ContourVersion)
	require.Equal(t, radiusRelease.Config, state.RadiusValues)
}

// Test_Helm_CheckRadiusInstall_ContourStatus verifies that CheckRadiusInstall reports the status of the Contour release,
// so that rad install kubernetes can tell the user how to repair a release that is not deployed.
func Test_Helm_CheckRadiusInstall_ContourStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		status          releasecommon.Status
		chart           *chart.Chart
		wantNeedsRepair bool
		wantErr         string
	}{
		{name: "deployed", status: releasecommon.StatusDeployed},
		{name: "failed", status: releasecommon.StatusFailed, wantNeedsRepair: true},
		{name: "pending install", status: releasecommon.StatusPendingInstall, wantNeedsRepair: true},
		{name: "pending upgrade", status: releasecommon.StatusPendingUpgrade, wantNeedsRepair: true},
		{name: "superseded", status: releasecommon.StatusSuperseded},
		{name: "release without chart metadata", status: releasecommon.StatusDeployed, chart: &chart.Chart{}, wantErr: "failed to get chart version for release: contour (chart or metadata is nil)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mockHelmClient := NewMockHelmClient(gomock.NewController(t))
			options := NewDefaultClusterOptions()
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), options.Radius.ReleaseName).Return(nil, driver.ErrReleaseNotFound).Times(1)
			contourChart := tt.chart
			if contourChart == nil {
				contourChart = &chart.Chart{Metadata: &chart.Metadata{Version: "0.1.0", AppVersion: "1.32.0"}}
			}
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), options.Contour.ReleaseName).
				Return(&releasev1.Release{Name: options.Contour.ReleaseName, Version: 1, Chart: contourChart, Info: &releasev1.Info{Status: tt.status}}, nil).
				Times(1)

			state, err := (&Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}).CheckRadiusInstall("test-context")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, "failed to check Contour installation (release: contour, namespace: radius-system, context: test-context)")
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.True(t, state.ContourInstalled)
			require.Equal(t, "1.32.0", state.ContourVersion)
			require.Equal(t, string(tt.status), state.ContourStatus)
			require.Equal(t, tt.wantNeedsRepair, state.ContourNeedsRepair())
		})
	}
}

func Test_InstallState_ContourNeedsRepair(t *testing.T) {
	t.Parallel()

	require.False(t, InstallState{}.ContourNeedsRepair(), "Contour is not installed")
	require.False(t, InstallState{ContourInstalled: true}.ContourNeedsRepair(), "the status is unknown")
	require.True(t, InstallState{ContourInstalled: true, ContourStatus: "failed"}.ContourNeedsRepair())
	require.True(t, InstallState{ContourInstalled: true, ContourStatus: "pending-rollback"}.ContourNeedsRepair())
}

func Test_Helm_HistoryConsumers_RevisionOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		latestStatus     releasecommon.Status
		latestAppVersion string
		expectedVersion  string
		expectedRollback int
	}{
		{"deployed", releasecommon.StatusDeployed, "0.62.0-rc.2", "0.62.0-rc.2", 10},
		{"pending upgrade", releasecommon.StatusPendingUpgrade, "0.62.0-rc.2", "0.61.1", 9},
		{"failed upgrade", releasecommon.StatusFailed, "0.62.0-rc.2", "0.61.1", 9},
		{"rollback with newer revision", releasecommon.StatusDeployed, "0.60.3", "0.60.3", 9},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			newRelease := func(revision int, appVersion string, status releasecommon.Status) *releasev1.Release {
				return &releasev1.Release{
					Name:    "radius",
					Version: revision,
					Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: appVersion, AppVersion: appVersion}},
					Info:    &releasev1.Info{Status: status},
				}
			}
			previous := newRelease(9, "0.60.2", releasecommon.StatusSuperseded)
			current := newRelease(10, "0.61.1", releasecommon.StatusDeployed)
			latest := newRelease(11, tt.latestAppVersion, tt.latestStatus)
			failed := newRelease(12, "0.62.0", releasecommon.StatusFailed)
			if tt.latestStatus == releasecommon.StatusDeployed {
				current.Info.Status = releasecommon.StatusSuperseded
			}
			configuration := newHistoryTestConfiguration([]release.Releaser{current, latest, failed, previous}, nil)

			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().
				RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
				DoAndReturn(func(_ *helm.Configuration, name string) ([]*releasev1.Release, error) {
					return NewHelmClient().RunHelmHistory(configuration, name)
				}).Times(5) // Includes failed-release value recovery and the final rollback history check.
			client.EXPECT().
				RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
				Return(failed, nil)
			client.EXPECT().
				RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), contourReleaseName).
				Return(nil, driver.ErrReleaseNotFound)
			client.EXPECT().
				RunHelmRollback(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius", tt.expectedRollback, true).
				Return(nil, nil)
			impl := withoutUCPAPIService(&Impl{Helm: client, newRotationStore: emptyRotationTestStore})

			state, err := impl.CheckRadiusInstall("test-context")
			require.NoError(t, err)
			require.True(t, state.RadiusInstalled)
			require.Equal(t, tt.expectedVersion, state.RadiusVersion)

			revisions, err := impl.GetRadiusRevisions(t.Context(), "test-context")
			require.NoError(t, err)
			require.Len(t, revisions, 4)
			require.Equal(t, []int{12, 11, 10, 9}, []int{
				revisions[0].Revision, revisions[1].Revision, revisions[2].Revision, revisions[3].Revision,
			})

			require.NoError(t, impl.RollbackRadius(t.Context(), "test-context"))
		})
	}
}

type defaultContourGatewayCalls struct {
	configureCalls int
	removeCalls    int
	kubeContext    string
}

func (c *defaultContourGatewayCalls) configure(ctx context.Context, kubeContext string) error {
	c.configureCalls++
	c.kubeContext = kubeContext
	return nil
}

func (c *defaultContourGatewayCalls) remove(ctx context.Context, kubeContext string) error {
	c.removeCalls++
	c.kubeContext = kubeContext
	return nil
}

func Test_Helm_CheckRadiusInstall_ErrorOnQuery(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	// First call (Radius) returns an error – the method should propagate it.
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Radius.ReleaseName).
		Return(nil, fmt.Errorf("query failed")).
		Times(1)

	// No further expectations – function should exit early.
	_, err := impl.CheckRadiusInstall(kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "query failed")
}

func Test_Helm_UpgradeRadius(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)

	gatewayCalls := &defaultContourGatewayCalls{}
	impl := withoutUCPAPIService(&Impl{
		Helm:                           mockHelmClient,
		configureDefaultContourGateway: gatewayCalls.configure,
		contourCluster:                 staticCRDs(contourBundleCRDs()...), newRotationStore: emptyRotationTestStore,
	})
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()
	// Use non-default timeouts so the Helm upgrade expectations below prove UpgradeRadius
	// forwards the configured budget rather than a hard-coded or zero value.
	options.Radius.Timeout = 12 * time.Minute
	options.Contour.Timeout = 7 * time.Minute

	// Helper to create a dummy release with the given version.
	newRel := func(name, ver string) *releasev1.Release {
		return &releasev1.Release{
			Name:  name,
			Chart: &chart.Chart{Metadata: &chart.Metadata{Version: ver, AppVersion: ver}},
			Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
		}
	}

	// Mock Helm Pull for Radius
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			// Simulate downloading the chart to the temp dir
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	// Mock Helm Chart Load for Radius
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{}, nil).Times(1)

	radiusRelease := newRel(options.Radius.ReleaseName, "0.1.0")

	// Mock Helm Upgrade for Radius
	migration := expectControllerStrategyMigration(mockHelmClient, true)
	mockHelmClient.EXPECT().RunHelmUpgrade(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "radius", "radius-system", true, true, options.Radius.Timeout).Return(radiusRelease, nil).After(migration).Times(1)

	// Contour is installed, and its release installed the Gateway API CRDs.
	contourRelease := newRel(options.Contour.ReleaseName, "0.1.0")
	contourRelease.Manifest = crdManifest(contourBundleCRDs()...)
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(contourRelease, nil).Times(1)
	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return([]*releasev1.Release{contourRelease}, nil).Times(1)

	// Mock Helm Pull for Contour
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), options.Contour.ReleaseName).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			// Simulate downloading the chart to the temp dir
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: contour\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	// Mock Helm Chart Load for Contour
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(newTestContourChart(), nil).Times(1)

	// Mock Helm Upgrade for Contour
	var contourValues map[string]any
	mockHelmClient.EXPECT().RunHelmUpgrade(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "contour", "radius-system", false, true, options.Contour.Timeout).
		DoAndReturn(func(_ *helm.Configuration, _ *chart.Chart, vals map[string]any, _ string, _ string, _ bool, _ bool, _ time.Duration) (*releasev1.Release, error) {
			contourValues = vals
			return contourRelease, nil
		}).Times(1)

	expectRadiusBaseline(t, mockHelmClient, options)
	err := impl.UpgradeRadius(ctx, options, kubeContext)
	require.NoError(t, err)
	require.Equal(t, 1, gatewayCalls.configureCalls)
	require.Equal(t, kubeContext, gatewayCalls.kubeContext)

	// Contour keeps managing the CRDs that it installed. Switching to false would make Helm delete them.
	require.Equal(t, true, nestedValue(contourValues, "gatewayAPI", "manageCRDs"))
}

func Test_Helm_UpgradeRadius_ContourNotInstalled(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)

	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient})
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	// Helper to create a dummy release with the given version.
	newRel := func(name, ver string) *releasev1.Release {
		return &releasev1.Release{
			Name:  name,
			Chart: &chart.Chart{Metadata: &chart.Metadata{Version: ver, AppVersion: ver}},
			Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
		}
	}

	// Mock Helm Pull for Radius
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			// Simulate downloading the chart to the temp dir
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	// Mock Helm Chart Load for Radius
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{}, nil).Times(1)

	radiusRelease := newRel(options.Radius.ReleaseName, "0.1.0")

	// Mock Helm Upgrade for Radius
	expectControllerStrategyMigration(mockHelmClient, true)
	mockHelmClient.EXPECT().RunHelmUpgrade(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "radius", "radius-system", true, true, gomock.Any()).Return(radiusRelease, nil).Times(1)

	// Contour is NOT installed
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(nil, driver.ErrReleaseNotFound).Times(1)

	// No Contour-related mocks should be called since Contour is not installed

	expectRadiusBaseline(t, mockHelmClient, options)
	err := impl.UpgradeRadius(ctx, options, kubeContext)
	require.NoError(t, err)
}

func Test_PopulateDefaultClusterOptions(t *testing.T) {
	t.Parallel()

	custom := CLIClusterOptions{
		Radius: ChartOptions{
			Reinstall:    true,
			ChartPath:    "custom-path",
			SetArgs:      []string{"foo=bar"},
			SetFileArgs:  []string{"cert=./ca.crt"},
			ChartVersion: "1.2.3",
		},
		ResetValues: true,
	}

	opts := PopulateDefaultClusterOptions(custom)

	require.True(t, opts.Radius.Reinstall)
	require.Equal(t, "custom-path", opts.Radius.ChartPath)
	require.Equal(t, []string{"foo=bar"}, opts.Radius.SetArgs)
	require.Equal(t, []string{"cert=./ca.crt"}, opts.Radius.SetFileArgs)
	require.Equal(t, "1.2.3", opts.Radius.ChartVersion)
	require.True(t, opts.ResetValues)

	// No --timeout was supplied, so the default readiness budget must be preserved.
	require.Equal(t, DefaultInstallTimeout, opts.Radius.Timeout)
}

// Test_PopulateDefaultClusterOptions_Timeout covers the `rad install kubernetes --timeout`
// override, including the sentinel values that must fall back to the default rather than
// configuring an instantly-expiring wait.
// See https://github.com/radius-project/radius/issues/10236.
func Test_PopulateDefaultClusterOptions_Timeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		timeout  time.Duration
		expected time.Duration
	}{
		{
			name:     "explicit timeout overrides the default",
			timeout:  30 * time.Minute,
			expected: 30 * time.Minute,
		},
		{
			name:     "explicit timeout shorter than the default is honored",
			timeout:  2 * time.Minute,
			expected: 2 * time.Minute,
		},
		{
			name:     "unset timeout keeps the default",
			timeout:  0,
			expected: DefaultInstallTimeout,
		},
		{
			name:     "negative timeout keeps the default",
			timeout:  -5 * time.Minute,
			expected: DefaultInstallTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := PopulateDefaultClusterOptions(CLIClusterOptions{
				Radius: ChartOptions{Timeout: tt.timeout},
			})

			require.Equal(t, tt.expected, opts.Radius.Timeout)
		})
	}
}

func Test_PopulateDefaultClusterOptions_ContourOverrides(t *testing.T) {
	t.Parallel()

	custom := CLIClusterOptions{
		Radius: ChartOptions{
			ChartRepo: "custom-radius-repo",
		},
		Contour: ChartOptions{
			Disabled:     true,
			ChartVersion: "2.0.0",
			ChartRepo:    "custom-contour-repo",
			ChartPath:    "custom-contour-path",
			SetArgs:      []string{"envoy.hostNetwork=true"},
			SetFileArgs:  []string{"cert=./contour-ca.crt"},
		},
	}

	opts := PopulateDefaultClusterOptions(custom)

	require.Equal(t, "custom-radius-repo", opts.Radius.ChartRepo)
	require.True(t, opts.Contour.Disabled)
	require.Equal(t, "2.0.0", opts.Contour.ChartVersion)
	require.Equal(t, "custom-contour-repo", opts.Contour.ChartRepo)
	require.Equal(t, "custom-contour-path", opts.Contour.ChartPath)
	require.Equal(t, []string{"envoy.hostNetwork=true"}, opts.Contour.SetArgs)
	require.Equal(t, []string{"cert=./contour-ca.crt"}, opts.Contour.SetFileArgs)
	require.False(t, opts.ResetValues)
}

func Test_Helm_UpgradeRadius_RadiusUpgradeError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)

	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient})
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	// Mock Helm Pull for Radius
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	// Mock Helm Chart Load for Radius
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{}, nil).Times(1)

	// Contour is not installed, so it is not checked or upgraded.
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(nil, driver.ErrReleaseNotFound).Times(1)

	// Mock Helm Upgrade for Radius - return error
	expectControllerStrategyMigration(mockHelmClient, true)
	mockHelmClient.EXPECT().
		RunHelmUpgrade(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "radius", "radius-system", true, true, gomock.Any()).
		Return(nil, fmt.Errorf("upgrade failed")).
		Times(1)

	expectRadiusBaseline(t, mockHelmClient, options)
	err := impl.UpgradeRadius(ctx, options, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to upgrade Radius")
}

func Test_Helm_UpgradeRadius_ContourUpgradeError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)

	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient, contourCluster: staticCRDs()})
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	newRel := func(name, ver string) *releasev1.Release {
		return &releasev1.Release{
			Name:  name,
			Chart: &chart.Chart{Metadata: &chart.Metadata{Version: ver, AppVersion: ver}},
			Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
		}
	}

	// Mock Helm Pull for Radius
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	// Mock Helm Chart Load for Radius
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{}, nil).Times(1)

	radiusRelease := newRel(options.Radius.ReleaseName, "0.1.0")

	// Mock Helm Upgrade for Radius - succeeds
	expectControllerStrategyMigration(mockHelmClient, true)
	mockHelmClient.EXPECT().
		RunHelmUpgrade(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "radius", "radius-system", true, true, gomock.Any()).
		Return(radiusRelease, nil).Times(1)

	// Contour is installed
	contourRelease := newRel(options.Contour.ReleaseName, "0.1.0")
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(contourRelease, nil).Times(1)
	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return([]*releasev1.Release{contourRelease}, nil).Times(1)

	// Mock Helm Pull for Contour
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), options.Contour.ReleaseName).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: contour\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	// Mock Helm Chart Load for Contour
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(newTestContourChart(), nil).Times(1)

	// Mock Helm Upgrade for Contour - return error
	mockHelmClient.EXPECT().
		RunHelmUpgrade(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "contour", "radius-system", false, true, gomock.Any()).
		Return(nil, fmt.Errorf("contour upgrade failed")).
		Times(1)

	expectRadiusBaseline(t, mockHelmClient, options)
	err := impl.UpgradeRadius(ctx, options, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to upgrade Contour")
}

func Test_Helm_UpgradeRadius_CheckInstallError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	// Mock Helm Pull for Radius
	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)

	// Mock Helm Chart Load for Radius
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{}, nil).Times(1)

	// Checking the Contour release fails, so nothing is upgraded.
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(nil, fmt.Errorf("connection error")).Times(1)

	expectRadiusBaseline(t, mockHelmClient, options)
	err := impl.UpgradeRadius(ctx, options, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to check Contour installation status")
}

// Test_Helm_UpgradeRadius_ResetValues verifies that opting into --reset-values flips
// the reuseValues argument passed to RunHelmUpgrade from true to false, so Helm
// discards previously-stored user values for the release.
func Test_Helm_UpgradeRadius_ResetValues(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)

	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient})
	ctx := t.Context()
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()
	options.ResetValues = true
	// The deployed chart ignored this provider override. A reset must neither
	// validate it against the target chart nor reuse its enabled mode.
	options.RadiusReleaseChart = &chart.Chart{Metadata: &chart.Metadata{Name: "radius"}}
	options.RadiusReleaseValues = map[string]any{"global": map[string]any{"rbac": map[string]any{
		"enabled": true, "tls": map[string]any{"provider": "external"},
	}}}

	newRel := func(name, ver string) *releasev1.Release {
		return &releasev1.Release{
			Name:  name,
			Chart: &chart.Chart{Metadata: &chart.Metadata{Version: ver, AppVersion: ver}},
			Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
		}
	}

	mockHelmClient.EXPECT().
		RunHelmPull(gomock.Any(), fmt.Sprintf("%s/%s", options.Radius.ChartRepo, options.Radius.ReleaseName)).
		DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
			pull := helm.NewPull(pullopts...)
			err := os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: radius\nversion: 0.1.0"), 0644)
			require.NoError(t, err)
			return "Pulled", nil
		}).Times(1)
	mockHelmClient.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{Metadata: protocolMetadata("", "")}, nil).Times(1)

	radiusRelease := newRel(options.Radius.ReleaseName, "0.1.0")

	// reuseValues argument (last) MUST be false when ResetValues is opted into.
	expectControllerStrategyMigration(mockHelmClient, false)
	mockHelmClient.EXPECT().
		RunHelmUpgrade(gomock.AssignableToTypeOf(&helm.Configuration{}), gomock.AssignableToTypeOf(&chart.Chart{}), gomock.Any(), "radius", "radius-system", true, false, gomock.Any()).
		Return(radiusRelease, nil).
		Times(1)

	// Contour is absent, so we don't have to set up Contour mocks.
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(nil, driver.ErrReleaseNotFound).Times(1)

	expectRadiusBaseline(t, mockHelmClient, options)
	err := impl.UpgradeRadius(ctx, options, kubeContext)
	require.NoError(t, err)
}

func Test_Helm_RollbackRadius_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore})
	ctx := t.Context()
	kubeContext := "test-context"

	// Mock history with multiple versions
	history := []*releasev1.Release{
		{Version: 1, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 2, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
	}

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(2)

	mockHelmClient.EXPECT().
		RunHelmRollback(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius", 1, true).
		Return(history[0], nil).
		Times(1)

	err := impl.RollbackRadius(ctx, kubeContext)
	require.NoError(t, err)
}

func Test_Helm_RollbackRadius_PrereleaseOrdering(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		versions []string
		revision int
	}{
		{
			name:     "legacy RC nine before ten",
			versions: []string{"0.60.0-rc9", "0.60.0-rc10"},
			revision: 1,
		},
		{
			name:     "legacy RC preferred over older stable release",
			versions: []string{"0.59.0", "0.60.0-rc9", "0.60.0-rc10"},
			revision: 2,
		},
		{
			name:     "legacy RC names with prefix and metadata are preserved",
			versions: []string{"v0.60.0-rc9+previous", "v0.60.0-rc10+current"},
			revision: 1,
		},
		{
			name:     "newer legacy RC is skipped",
			versions: []string{"0.59.0", "0.60.0-rc10", "0.60.0-rc9"},
			revision: 1,
		},
		{
			name:     "dotted RC nine before ten",
			versions: []string{"0.60.0-rc.9", "0.60.0-rc.10"},
			revision: 1,
		},
		{
			name:     "mixed RC formats retain semantic version ordering",
			versions: []string{"0.59.0", "0.60.0-rc1", "0.60.0-rc.2"},
			revision: 1,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			mockHelmClient := NewMockHelmClient(ctrl)
			impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore})
			history := make([]*releasev1.Release, 0, len(testCase.versions))
			for index, chartVersion := range testCase.versions {
				history = append(history, &releasev1.Release{
					Version: index + 1,
					Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: chartVersion}},
					Info:    &releasev1.Info{Status: releasecommon.StatusSuperseded},
				})
			}
			history[len(history)-1].Info.Status = releasecommon.StatusDeployed

			mockHelmClient.EXPECT().
				RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
				Return(history, nil).
				Times(2)
			mockHelmClient.EXPECT().
				RunHelmRollback(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius", testCase.revision, true).
				Return(releaseRevision(history, testCase.revision), nil).
				Times(1)

			require.NoError(t, impl.RollbackRadius(t.Context(), "test-context"))
			for index, chartVersion := range testCase.versions {
				require.Equal(t, chartVersion, history[index].Chart.Metadata.Version)
			}
		})
	}
}

func Test_Helm_RollbackRadius_NoOlderVersion(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"

	// Mock history with only one version
	history := []*releasev1.Release{
		{Version: 1, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
	}
	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(1)

	err := impl.RollbackRadius(ctx, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no previous revision available for rollback")
}

func Test_Helm_RollbackRadius_SameVersionSkipped(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"

	// Mock history with same versions (no semantic rollback available)
	history := []*releasev1.Release{
		{Version: 1, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 2, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
	}
	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(1)

	err := impl.RollbackRadius(ctx, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no older version found for rollback. Current version 0.46.0 is the oldest available")
}

func Test_Helm_RollbackRadius_HistoryError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(nil, fmt.Errorf("history error")).
		Times(1)

	err := impl.RollbackRadius(ctx, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get release history")
}

func Test_Helm_RollbackRadiusToRevision_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore})
	ctx := t.Context()
	kubeContext := "test-context"
	targetRevision := 3

	// Mock history containing the target revision
	history := []*releasev1.Release{
		{Version: 1, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 2, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 3, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 4, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
	}

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(2)

	mockHelmClient.EXPECT().
		RunHelmRollback(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius", targetRevision, true).
		Return(releaseRevision(history, targetRevision), nil).
		Times(1)

	err := impl.RollbackRadiusToRevision(ctx, kubeContext, targetRevision)
	require.NoError(t, err)
}

func Test_Helm_RollbackRadiusToRevision_RevisionNotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"
	targetRevision := 999

	// Mock history without the target revision
	history := []*releasev1.Release{
		{Version: 1, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 2, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
	}
	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(1)

	err := impl.RollbackRadiusToRevision(ctx, kubeContext, targetRevision)
	require.Error(t, err)
	require.Contains(t, err.Error(), "revision 999 not found in release history")
}

func Test_Helm_RollbackRadiusToRevision_RollbackError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := withoutUCPAPIService(&Impl{Helm: mockHelmClient})
	ctx := t.Context()
	kubeContext := "test-context"
	targetRevision := 1

	// Mock history containing the target revision
	history := []*releasev1.Release{
		{Version: 1, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}}, Info: &releasev1.Info{Status: "superseded"}},
		{Version: 2, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: "deployed"}},
	}

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(2)

	mockHelmClient.EXPECT().
		RunHelmRollback(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius", targetRevision, true).
		Return(nil, fmt.Errorf("rollback failed")).
		Times(1)

	err := impl.RollbackRadiusToRevision(ctx, kubeContext, targetRevision)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to rollback Radius to revision 1")
}

func Test_Helm_GetRadiusRevisions_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"

	// Mock history with multiple versions
	history := []*releasev1.Release{
		{
			Version: 1,
			Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}},
			Info: &releasev1.Info{
				Status:        releasecommon.StatusSuperseded,
				FirstDeployed: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
				LastDeployed:  time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
				Description:   "Install complete",
			},
		},
		{
			Version: 2,
			Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}},
			Info: &releasev1.Info{
				Status:        releasecommon.StatusDeployed,
				FirstDeployed: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
				LastDeployed:  time.Date(2023, 1, 2, 14, 30, 0, 0, time.UTC),
				Description:   "Upgrade complete",
			},
		},
	}

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(1)

	revisions, err := impl.GetRadiusRevisions(ctx, kubeContext)
	require.NoError(t, err)
	require.Len(t, revisions, 2)

	// Check that revisions are in reverse order (latest first)
	require.Equal(t, 2, revisions[0].Revision)
	require.Equal(t, "0.46.0", revisions[0].ChartVersion)
	require.Equal(t, "deployed", revisions[0].Status)
	require.Equal(t, "Upgrade complete", revisions[0].Description)
	require.Equal(t, "2023-01-02 14:30:00", revisions[0].UpdatedAt)

	require.Equal(t, 1, revisions[1].Revision)
	require.Equal(t, "0.45.0", revisions[1].ChartVersion)
	require.Equal(t, "superseded", revisions[1].Status)
	require.Equal(t, "Install complete", revisions[1].Description)
	require.Equal(t, "2023-01-01 12:00:00", revisions[1].UpdatedAt)
}

func Test_Helm_GetRadiusRevisions_NoRevisions(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"

	// Mock empty history
	history := []*releasev1.Release{}

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(1)

	_, err := impl.GetRadiusRevisions(ctx, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no revisions found for Radius installation")
}

func Test_Helm_GetRadiusRevisions_HistoryError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(nil, fmt.Errorf("history error")).
		Times(1)

	_, err := impl.GetRadiusRevisions(ctx, kubeContext)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get release history")
}

func Test_Helm_GetRadiusRevisions_MultipleUpgradesWithDifferentTimestamps(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	ctx := t.Context()
	kubeContext := "test-context"

	// Mock history simulating multiple upgrades and rollbacks across different days
	// This test validates that each revision shows its own LastDeployed timestamp,
	// not the FirstDeployed timestamp which would be the same for all revisions
	history := []*releasev1.Release{
		{
			Version: 1,
			Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}},
			Info: &releasev1.Info{
				Status:        releasecommon.StatusSuperseded,
				FirstDeployed: time.Date(2023, 1, 1, 10, 0, 0, 0, time.UTC),
				LastDeployed:  time.Date(2023, 1, 1, 10, 0, 0, 0, time.UTC),
				Description:   "Install complete",
			},
		},
		{
			Version: 2,
			Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}},
			Info: &releasev1.Info{
				Status:        releasecommon.StatusSuperseded,
				FirstDeployed: time.Date(2023, 1, 1, 10, 0, 0, 0, time.UTC),
				LastDeployed:  time.Date(2023, 1, 2, 15, 30, 0, 0, time.UTC),
				Description:   "Upgrade complete",
			},
		},
		{
			Version: 3,
			Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: "0.45.0"}},
			Info: &releasev1.Info{
				Status:        releasecommon.StatusSuperseded,
				FirstDeployed: time.Date(2023, 1, 1, 10, 0, 0, 0, time.UTC),
				LastDeployed:  time.Date(2023, 1, 3, 9, 15, 0, 0, time.UTC),
				Description:   "Rollback to 1",
			},
		},
		{
			Version: 4,
			Chart:   &chart.Chart{Metadata: &chart.Metadata{Version: "0.47.0"}},
			Info: &releasev1.Info{
				Status:        releasecommon.StatusDeployed,
				FirstDeployed: time.Date(2023, 1, 1, 10, 0, 0, 0, time.UTC),
				LastDeployed:  time.Date(2023, 1, 4, 11, 45, 0, 0, time.UTC),
				Description:   "Upgrade complete",
			},
		},
	}

	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), "radius").
		Return(history, nil).
		Times(1)

	revisions, err := impl.GetRadiusRevisions(ctx, kubeContext)
	require.NoError(t, err)
	require.Len(t, revisions, 4)

	// Verify that each revision has its own unique LastDeployed timestamp
	// (not the same FirstDeployed timestamp for all)
	require.Equal(t, 4, revisions[0].Revision)
	require.Equal(t, "0.47.0", revisions[0].ChartVersion)
	require.Equal(t, "deployed", revisions[0].Status)
	require.Equal(t, "2023-01-04 11:45:00", revisions[0].UpdatedAt)

	require.Equal(t, 3, revisions[1].Revision)
	require.Equal(t, "0.45.0", revisions[1].ChartVersion)
	require.Equal(t, "superseded", revisions[1].Status)
	require.Equal(t, "2023-01-03 09:15:00", revisions[1].UpdatedAt)

	require.Equal(t, 2, revisions[2].Revision)
	require.Equal(t, "0.46.0", revisions[2].ChartVersion)
	require.Equal(t, "superseded", revisions[2].Status)
	require.Equal(t, "2023-01-02 15:30:00", revisions[2].UpdatedAt)

	require.Equal(t, 1, revisions[3].Revision)
	require.Equal(t, "0.45.0", revisions[3].ChartVersion)
	require.Equal(t, "superseded", revisions[3].Status)
	require.Equal(t, "2023-01-01 10:00:00", revisions[3].UpdatedAt)
}

func Test_Helm_CheckRadiusInstall_UsesAppVersion(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockHelmClient := NewMockHelmClient(ctrl)
	impl := &Impl{Helm: mockHelmClient, newRotationStore: emptyRotationTestStore}
	kubeContext := "test-context"
	options := NewDefaultClusterOptions()

	// Helper to create a dummy release with both chart version and app version.
	newRelWithAppVersion := func(name, chartVer, appVer string) *releasev1.Release {
		return &releasev1.Release{
			Name:  name,
			Chart: &chart.Chart{Metadata: &chart.Metadata{Version: chartVer, AppVersion: appVer}},
		}
	}

	// Create release with both chart version and app version
	radiusRelease := newRelWithAppVersion(options.Radius.ReleaseName, "1.0.0", "v0.43.0")
	// Set the release status to deployed for the history check
	radiusRelease.Info = &releasev1.Info{Status: releasecommon.StatusDeployed}

	// Radius is installed with AppVersion, Contour not installed.
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Radius.ReleaseName).
		Return(radiusRelease, nil).Times(1)
	// Mock the history call that happens when Radius is installed
	mockHelmClient.EXPECT().
		RunHelmHistory(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Radius.ReleaseName).
		Return([]*releasev1.Release{radiusRelease}, nil).Times(1)
	mockHelmClient.EXPECT().
		RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), options.Contour.ReleaseName).
		Return(nil, driver.ErrReleaseNotFound).Times(1)

	state, err := impl.CheckRadiusInstall(kubeContext)
	require.NoError(t, err)
	require.True(t, state.RadiusInstalled)
	require.False(t, state.ContourInstalled)
	// Should return AppVersion (v0.43.0) instead of chart Version (1.0.0)
	require.Equal(t, "v0.43.0", state.RadiusVersion)
	require.Equal(t, "", state.ContourVersion)
}

func TestRadiusActionModeValidatesEngineAPIServer(t *testing.T) {
	selected := loadStageTestChart(t)
	for _, tc := range []struct {
		apiServer string
		valid     bool
	}{
		{apiServer: "", valid: true},
		{apiServer: "https://10.96.0.1:443", valid: true},
		{apiServer: "https://[fd00::1]:6443", valid: true},
		{apiServer: "https://kubernetes.default.svc", valid: true},
		{apiServer: "http://10.96.0.1:443"},
		{apiServer: "https://:443"},
		{apiServer: "https://10.96.0.1:"},
		{apiServer: "https://10.96.0.1:0"},
		{apiServer: "https://10.96.0.1:70000"},
	} {
		t.Run(tc.apiServer, func(t *testing.T) {
			values := map[string]any{
				"global": map[string]any{"rbac": map[string]any{"enabled": true}},
				"de":     map[string]any{"tag": "test-fixture", "internalAuth": map[string]any{"enabled": true, "apiServer": tc.apiServer}},
			}
			mode, err := radiusActionMode(selected, values, nil, ChartOptions{ReleaseName: radiusReleaseName, Namespace: RadiusSystemNamespace}, false)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, authz.ModeEnforce, mode)
				return
			}
			require.ErrorContains(t, err, "de.internalAuth.apiServer must be an https URL with only a host and optional port")
		})
	}
}

func TestRollbackRejectsUnsupportedEngineProviderBeforeTrustChanges(t *testing.T) {
	client := NewMockHelmClient(gomock.NewController(t))
	history := []*releasev1.Release{{
		Version: 1, Chart: manifestTestChart(t, ""),
		Config: map[string]any{"global": map[string]any{"rbac": map[string]any{
			"enabled": true, "tls": map[string]any{"provider": "external"},
		}}},
	}, {Version: 2, Chart: manifestTestChart(t, ""), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}}
	client.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil)
	impl := &Impl{Helm: client, newRotationStore: emptyRotationTestStore}
	require.ErrorContains(t, impl.RollbackRadiusToRevision(t.Context(), "test-context", 1), "selected Radius chart does not support global.rbac.tls")
}
