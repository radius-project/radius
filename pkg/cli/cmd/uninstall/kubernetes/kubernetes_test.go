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

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/prompt"

	"github.com/radius-project/radius/pkg/cli/helm"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	corerpv20231001 "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	"github.com/radius-project/radius/test/radcli"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/types"
)

type errorApplicationsFactory struct {
	*connections.MockFactory
	err error
}

func (f *errorApplicationsFactory) CreateApplicationsManagementClient(ctx context.Context, workspace workspaces.Workspace) (clients.ApplicationsManagementClient, error) {
	return nil, f.err
}

func Test_CommandValidation(t *testing.T) {
	radcli.SharedCommandValidation(t, NewCommand)
}

func Test_Validate(t *testing.T) {
	testcases := []radcli.ValidateInput{
		{
			Name:          "valid",
			Input:         []string{},
			ExpectedValid: true,
		},
		{
			Name:          "valid (advanced)",
			Input:         []string{"--kubecontext", "test-context"},
			ExpectedValid: true,
		},
		{
			Name:          "too many args",
			Input:         []string{"blah"},
			ExpectedValid: false,
		},
	}
	radcli.SharedValidateValidation(t, NewCommand, testcases)
}

func confirmedPurgeOptions() helm.ClusterOptions {
	options := helm.NewDefaultClusterOptions()
	options.Purge = true
	return options
}

// expectPurgeRecheck expects the read-only recheck that runs after UninstallRadius and before the purge deletes.
func expectPurgeRecheck(helmMock *helm.MockInterface) {
	helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{}, nil)
	helmMock.EXPECT().CheckRadiusLifecycle(gomock.Any(), confirmedPurgeOptions(), "test-context").Return(nil)
}

func Test_Run(t *testing.T) {
	t.Run("Success: Installed -> Uninstalled", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		helmMock := helm.NewMockInterface(ctrl)
		outputMock := &output.MockOutput{}
		promptMock := prompt.NewMockInterface(ctrl)

		ctx := t.Context()
		runner := &Runner{
			Helm:        helmMock,
			Output:      outputMock,
			Connections: &connections.MockFactory{},
			Prompter:    promptMock,

			KubeContext: "test-context",
		}

		helmMock.EXPECT().CheckRadiusInstall("test-context").
			Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version"}, nil).
			Times(1)

		helmMock.EXPECT().CertManagerInstalledByRad("test-context").
			Return(helm.CertManagerRelease{}, nil).
			Times(1)

		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).
			Return(prompt.ConfirmYes, nil).
			Times(1)

		helmMock.EXPECT().UninstallRadius(ctx, helm.NewDefaultClusterOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil).
			Times(1)

		err := runner.Run(ctx)
		require.NoError(t, err)

		expectedWrites := []any{
			output.LogOutput{
				Format: "About to uninstall Radius. This will remove:",
			},
			output.LogOutput{
				Format: "- Helm releases: %s",
				Params: []any{"radius"},
			},
			output.LogOutput{
				Format: "Radius was uninstalled successfully. Any existing data will be retained for future installations. Local configuration is also retained. Use the `rad workspace` command if updates are needed to your configuration.",
			},
		}
		require.Equal(t, expectedWrites, outputMock.Writes)
	})

	t.Run("Success: Installed -> Uninstalled -> Purge", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		helmMock := helm.NewMockInterface(ctrl)
		outputMock := &output.MockOutput{}
		k8sMock := kubernetes.NewMockInterface(ctrl)
		appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
		promptMock := prompt.NewMockInterface(ctrl)
		connFactory := &connections.MockFactory{ApplicationsManagementClient: appManagementClient}

		ctx := t.Context()
		runner := &Runner{
			Helm:        helmMock,
			Output:      outputMock,
			Kubernetes:  k8sMock,
			Connections: connFactory,
			Prompter:    promptMock,

			KubeContext: "test-context",
			Purge:       true,
		}

		envID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/environments/test-env"
		environment := corerpv20231001.EnvironmentResource{
			ID:   new(envID),
			Name: new("test-env"),
			Properties: &corerpv20231001.EnvironmentProperties{
				Compute: &corerpv20231001.KubernetesCompute{
					Kind:      new("Kubernetes"),
					Namespace: new("testenv-ns"),
				},
			},
		}

		appManagementClient.EXPECT().ListEnvironmentsAll(ctx).
			Return([]corerpv20231001.EnvironmentResource{environment}, nil).
			Times(1)

		appManagementClient.EXPECT().DeleteEnvironment(ctx, envID).
			Return(true, nil).
			Times(1)

		helmMock.EXPECT().CheckRadiusInstall("test-context").
			Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version", ContourInstalled: true}, nil).
			Times(1)

		helmMock.EXPECT().CertManagerInstalledByRad("test-context").
			Return(ownedCertManager(2), nil).
			Times(2) // before the prompt and again before deleting environments
		helmMock.EXPECT().CheckRadiusUninstall(gomock.Any(), confirmedPurgeOptions(), "test-context", ownedCertManager(2)).
			Return(nil) // after the prompt and before deleting environments

		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).
			Return(prompt.ConfirmYes, nil).
			Times(1)

		helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", ownedCertManager(2)).
			Return(nil).
			Times(1)

		expectedCleanup := kubernetes.CleanupPlan{
			Namespaces:    []string{helm.RadiusSystemNamespace, "testenv-ns"},
			NamespaceUIDs: pinNamespaces(k8sMock, helm.RadiusSystemNamespace, "testenv-ns"),
			APIServices:   []string{ucpAPIServiceName},
			CRDs:          radiusCRDs,
		}
		expectPurgeRecheck(helmMock)
		k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", expectedCleanup).Return(nil).Times(1)

		err := runner.Run(ctx)
		require.NoError(t, err)

		expectedWrites := []any{
			output.LogOutput{
				Format: "About to uninstall Radius. This will remove:",
			},
			output.LogOutput{
				Format: "- Helm releases: %s",
				Params: []any{"radius, contour, cert-manager"},
			},
			output.LogOutput{
				Format: "- Radius environments:",
			},
			output.LogOutput{
				Format: "  • %s (namespace %s)",
				Params: []any{envID, "testenv-ns"},
			},
			output.LogOutput{
				Format: "- Kubernetes namespaces: %s",
				Params: []any{"radius-system, testenv-ns"},
			},
			output.LogOutput{
				Format: "- Kubernetes API services: %s",
				Params: []any{ucpAPIServiceName},
			},
			output.LogOutput{
				Format: "- Kubernetes custom resource definitions: %s",
				Params: []any{strings.Join(radiusCRDs, ", ")},
			},
			output.LogOutput{
				Format: "Deleting environment %s",
				Params: []any{envID},
			},
			output.LogOutput{
				Format: "Removing APIService %s",
				Params: []any{ucpAPIServiceName},
			},
			output.LogOutput{
				Format: "Removing Radius custom resource definitions",
			},
			output.LogOutput{
				Format: "Deleting namespace %s",
				Params: []any{helm.RadiusSystemNamespace},
			},
			output.LogOutput{
				Format: "Deleting namespace %s",
				Params: []any{"testenv-ns"},
			},
			output.LogOutput{
				Format: "Waiting for resource deletions to finish...",
			},
			output.LogOutput{
				Format: "Radius was fully uninstalled. All data has been removed.",
			},
		}
		require.Equal(t, expectedWrites, outputMock.Writes)
	})

	t.Run("Warning: Skip deleting default namespace", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		helmMock := helm.NewMockInterface(ctrl)
		outputMock := &output.MockOutput{}
		k8sMock := kubernetes.NewMockInterface(ctrl)
		appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
		promptMock := prompt.NewMockInterface(ctrl)
		connFactory := &connections.MockFactory{ApplicationsManagementClient: appManagementClient}

		ctx := t.Context()
		runner := &Runner{
			Helm:        helmMock,
			Output:      outputMock,
			Kubernetes:  k8sMock,
			Connections: connFactory,
			Prompter:    promptMock,

			KubeContext: "test-context",
			Purge:       true,
		}

		envID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/environments/test-env"
		environment := corerpv20231001.EnvironmentResource{
			ID:   new(envID),
			Name: new("test-env"),
			Properties: &corerpv20231001.EnvironmentProperties{
				Compute: &corerpv20231001.KubernetesCompute{
					Kind:      new("Kubernetes"),
					Namespace: new("default"),
				},
			},
		}

		appManagementClient.EXPECT().ListEnvironmentsAll(ctx).
			Return([]corerpv20231001.EnvironmentResource{environment}, nil).
			Times(1)

		appManagementClient.EXPECT().DeleteEnvironment(ctx, envID).
			Return(true, nil).
			Times(1)

		helmMock.EXPECT().CheckRadiusInstall("test-context").
			Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version"}, nil).
			Times(1)

		helmMock.EXPECT().CertManagerInstalledByRad("test-context").
			Return(helm.CertManagerRelease{}, nil).
			Times(2) // before the prompt and again before deleting environments
		helmMock.EXPECT().CheckRadiusUninstall(gomock.Any(), confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil) // after the prompt and before deleting environments

		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).
			Return(prompt.ConfirmYes, nil).
			Times(1)

		helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil).
			Times(1)

		expectedCleanup := kubernetes.CleanupPlan{
			Namespaces:    []string{helm.RadiusSystemNamespace},
			NamespaceUIDs: pinNamespaces(k8sMock, helm.RadiusSystemNamespace),
			APIServices:   []string{ucpAPIServiceName},
			CRDs:          radiusCRDs,
		}
		expectPurgeRecheck(helmMock)
		k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", expectedCleanup).Return(nil).Times(1)

		err := runner.Run(ctx)
		require.NoError(t, err)

		expectedWrites := []any{
			output.LogOutput{
				Format: "About to uninstall Radius. This will remove:",
			},
			output.LogOutput{
				Format: "- Helm releases: %s",
				Params: []any{"radius"},
			},
			output.LogOutput{
				Format: "- Radius environments:",
			},
			output.LogOutput{
				Format: "  • %s (namespace %s)",
				Params: []any{envID, "default"},
			},
			output.LogOutput{
				Format: "- Kubernetes namespaces: %s",
				Params: []any{"radius-system"},
			},
			output.LogOutput{
				Format: "- Kubernetes namespaces (skipped): %s",
				Params: []any{"default"},
			},
			output.LogOutput{
				Format: "- Kubernetes API services: %s",
				Params: []any{ucpAPIServiceName},
			},
			output.LogOutput{
				Format: "- Kubernetes custom resource definitions: %s",
				Params: []any{strings.Join(radiusCRDs, ", ")},
			},
			output.LogOutput{
				Format: "Deleting environment %s",
				Params: []any{envID},
			},
			output.LogOutput{
				Format: "Removing APIService %s",
				Params: []any{ucpAPIServiceName},
			},
			output.LogOutput{
				Format: "Removing Radius custom resource definitions",
			},
			output.LogOutput{
				Format: "Deleting namespace %s",
				Params: []any{helm.RadiusSystemNamespace},
			},
			output.LogOutput{
				Format: "Skipping deletion of namespace %s because Kubernetes does not allow deletion",
				Params: []any{"default"},
			},
			output.LogOutput{
				Format: "Waiting for resource deletions to finish...",
			},
			output.LogOutput{
				Format: "Radius was fully uninstalled. All data has been removed.",
			},
		}
		require.Equal(t, expectedWrites, outputMock.Writes)
	})

	t.Run("Cancel: User declines uninstall", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		helmMock := helm.NewMockInterface(ctrl)
		outputMock := &output.MockOutput{}
		promptMock := prompt.NewMockInterface(ctrl)

		ctx := t.Context()
		runner := &Runner{
			Helm:        helmMock,
			Output:      outputMock,
			Connections: &connections.MockFactory{},
			Prompter:    promptMock,

			KubeContext: "test-context",
		}

		helmMock.EXPECT().CheckRadiusInstall("test-context").
			Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version"}, nil).
			Times(1)

		helmMock.EXPECT().CertManagerInstalledByRad("test-context").
			Return(helm.CertManagerRelease{}, nil).
			Times(1)

		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).
			Return(prompt.ConfirmNo, nil).
			Times(1)

		err := runner.Run(ctx)
		require.NoError(t, err)

		expectedWrites := []any{
			output.LogOutput{
				Format: "About to uninstall Radius. This will remove:",
			},
			output.LogOutput{
				Format: "- Helm releases: %s",
				Params: []any{"radius"},
			},
			output.LogOutput{
				Format: "Uninstall cancelled.",
			},
		}
		require.Equal(t, expectedWrites, outputMock.Writes)
	})

	t.Run("Success: Installed -> Uninstalled (AssumeYes)", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		helmMock := helm.NewMockInterface(ctrl)
		outputMock := &output.MockOutput{}

		ctx := t.Context()
		runner := &Runner{
			Helm:       helmMock,
			Output:     outputMock,
			Kubernetes: kubernetes.NewMockInterface(ctrl),
			AssumeYes:  true,

			KubeContext: "test-context",
		}

		helmMock.EXPECT().CheckRadiusInstall("test-context").
			Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version"}, nil).
			Times(1)

		helmMock.EXPECT().CertManagerInstalledByRad("test-context").
			Return(helm.CertManagerRelease{}, nil).
			Times(1)

		helmMock.EXPECT().UninstallRadius(ctx, helm.NewDefaultClusterOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil).
			Times(1)

		err := runner.Run(ctx)
		require.NoError(t, err)

		expectedWrites := []any{
			output.LogOutput{
				Format: "About to uninstall Radius. This will remove:",
			},
			output.LogOutput{
				Format: "- Helm releases: %s",
				Params: []any{"radius"},
			},
			output.LogOutput{
				Format: "Skipping confirmation because --yes flag was provided.",
			},
			output.LogOutput{
				Format: "Radius was uninstalled successfully. Any existing data will be retained for future installations. Local configuration is also retained. Use the `rad workspace` command if updates are needed to your configuration.",
			},
		}
		require.Equal(t, expectedWrites, outputMock.Writes)
	})

	t.Run("Warning: Purge continues when environment discovery fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		helmMock := helm.NewMockInterface(ctrl)
		outputMock := &output.MockOutput{}
		k8sMock := kubernetes.NewMockInterface(ctrl)
		envErr := errors.New("failed to connect")
		factory := &errorApplicationsFactory{MockFactory: &connections.MockFactory{}, err: envErr}

		ctx := t.Context()
		runner := &Runner{
			Helm:        helmMock,
			Output:      outputMock,
			Kubernetes:  k8sMock,
			Connections: factory,
			AssumeYes:   true,

			KubeContext: "test-context",
			Purge:       true,
		}

		helmMock.EXPECT().CheckRadiusInstall("test-context").
			Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version", ContourInstalled: true}, nil).
			Times(1)

		helmMock.EXPECT().CertManagerInstalledByRad("test-context").
			Return(helm.CertManagerRelease{}, nil).
			Times(2) // before the prompt and again before deleting environments
		helmMock.EXPECT().CheckRadiusUninstall(gomock.Any(), confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil) // after the prompt and before deleting environments

		helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil).
			Times(1)

		expectedCleanup := kubernetes.CleanupPlan{
			Namespaces:    []string{helm.RadiusSystemNamespace},
			NamespaceUIDs: pinNamespaces(k8sMock, helm.RadiusSystemNamespace),
			APIServices:   []string{ucpAPIServiceName},
			CRDs:          radiusCRDs,
		}
		expectPurgeRecheck(helmMock)
		k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", expectedCleanup).Return(nil).Times(1)

		err := runner.Run(ctx)
		require.NoError(t, err)

		expectedWarningErr := fmt.Errorf("creating applications client: %w", envErr)
		expectedWrites := []any{
			output.LogOutput{
				Format: "%s: unable to enumerate Radius environments via Radius APIs: %v",
				Params: []any{logWarningPrefix, expectedWarningErr},
			},
			output.LogOutput{
				Format: "About to uninstall Radius. This will remove:",
			},
			output.LogOutput{
				Format: "- Helm releases: %s",
				Params: []any{"radius, contour"},
			},
			output.LogOutput{
				Format: "- Radius environments: unable to determine (Radius management APIs unreachable)",
			},
			output.LogOutput{
				Format: "- Kubernetes namespaces: %s",
				Params: []any{"radius-system"},
			},
			output.LogOutput{
				Format: "- Kubernetes API services: %s",
				Params: []any{ucpAPIServiceName},
			},
			output.LogOutput{
				Format: "- Kubernetes custom resource definitions: %s",
				Params: []any{strings.Join(radiusCRDs, ", ")},
			},
			output.LogOutput{
				Format: "Skipping confirmation because --yes flag was provided.",
			},
			output.LogOutput{
				Format: "%s: skipping Radius environment deletion because the Radius management APIs could not be reached",
				Params: []any{logWarningPrefix},
			},
			output.LogOutput{
				Format: "Removing APIService %s",
				Params: []any{ucpAPIServiceName},
			},
			output.LogOutput{
				Format: "Removing Radius custom resource definitions",
			},
			output.LogOutput{
				Format: "Deleting namespace %s",
				Params: []any{helm.RadiusSystemNamespace},
			},
			output.LogOutput{
				Format: "Waiting for resource deletions to finish...",
			},
			output.LogOutput{
				Format: "Radius was fully uninstalled. All data has been removed.",
			},
		}
		require.Equal(t, expectedWrites, outputMock.Writes)
	})

	t.Run("Warning: Purge continues when cert-manager ownership lookup fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		helmMock := helm.NewMockInterface(ctrl)
		outputMock := &output.MockOutput{}
		k8sMock := kubernetes.NewMockInterface(ctrl)
		appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
		connFactory := &connections.MockFactory{ApplicationsManagementClient: appManagementClient}
		lookupErr := errors.New("helm get failed")

		ctx := t.Context()
		runner := &Runner{
			Helm:        helmMock,
			Output:      outputMock,
			Kubernetes:  k8sMock,
			Connections: connFactory,
			AssumeYes:   true,

			KubeContext: "test-context",
			Purge:       true,
		}

		helmMock.EXPECT().CheckRadiusInstall("test-context").
			Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version"}, nil).
			Times(1)
		helmMock.EXPECT().CertManagerInstalledByRad("test-context").
			Return(helm.CertManagerRelease{}, lookupErr).
			Times(2) // before the prompt and again before deleting environments
		helmMock.EXPECT().CheckRadiusUninstall(gomock.Any(), confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil) // after the prompt and before deleting environments
		appManagementClient.EXPECT().ListEnvironmentsAll(ctx).
			Return([]corerpv20231001.EnvironmentResource{}, nil).
			Times(1)
		helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
			Return(nil).
			Times(1)

		expectedCleanup := kubernetes.CleanupPlan{
			Namespaces:    []string{helm.RadiusSystemNamespace},
			NamespaceUIDs: pinNamespaces(k8sMock, helm.RadiusSystemNamespace),
			APIServices:   []string{ucpAPIServiceName},
			CRDs:          radiusCRDs,
		}
		expectPurgeRecheck(helmMock)
		k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", expectedCleanup).Return(nil).Times(1)

		err := runner.Run(ctx)
		require.NoError(t, err)
		require.Contains(t, outputMock.Writes, output.LogOutput{
			Format: "%s: unable to check for a cert-manager installed by rad: %v",
			Params: []any{logWarningPrefix, lookupErr},
		})
		require.Contains(t, outputMock.Writes, output.LogOutput{
			Format: "Radius was fully uninstalled. All data has been removed.",
		})
	})
}

func Test_Run_RadiusNotInstalled(t *testing.T) {
	t.Parallel()

	notInstalled := output.LogOutput{Format: "Radius is not installed on the Kubernetes cluster"}
	certManagerPlan := []any{
		notInstalled,
		output.LogOutput{Format: "Found a cert-manager installed by rad. This will remove only:"},
		output.LogOutput{Format: "- Helm releases: %s", Params: []any{"cert-manager"}},
	}
	lookupErr := errors.New("helm get failed")
	pending := &helm.PendingCertManagerReleaseError{ErrorMessage: clierrors.Message("revision 2 is pending-upgrade")}

	tests := []struct {
		name          string
		owned         helm.CertManagerRelease
		ownedErr      error
		assumeYes     bool
		promptAnswer  string
		wantUninstall bool
		uninstallErr  error
		wantErr       error
		wantWrites    []any
	}{
		{
			name:       "owned pending cert-manager returns recovery diagnostic",
			ownedErr:   pending,
			wantErr:    pending,
			wantWrites: []any{notInstalled},
		},
		{
			name:       "cert-manager not owned by rad",
			wantWrites: []any{notInstalled},
		},
		{
			name:     "cert-manager ownership lookup fails",
			ownedErr: lookupErr,
			wantWrites: []any{
				notInstalled,
				output.LogOutput{Format: "%s: unable to check for a cert-manager installed by rad: %v", Params: []any{logWarningPrefix, lookupErr}},
			},
		},
		{
			name:          "owned cert-manager removed after confirmation",
			owned:         ownedCertManager(2),
			promptAnswer:  prompt.ConfirmYes,
			wantUninstall: true,
			wantWrites:    append(append([]any{}, certManagerPlan...), output.LogOutput{Format: "cert-manager cleanup finished."}),
		},
		{
			name:          "owned cert-manager removed with --yes",
			owned:         ownedCertManager(2),
			assumeYes:     true,
			wantUninstall: true,
			wantWrites: append(append([]any{}, certManagerPlan...),
				output.LogOutput{Format: "Skipping confirmation because --yes flag was provided."},
				output.LogOutput{Format: "cert-manager cleanup finished."},
			),
		},
		{
			name:         "owned cert-manager kept when user declines",
			owned:        ownedCertManager(2),
			promptAnswer: prompt.ConfirmNo,
			wantWrites:   append(append([]any{}, certManagerPlan...), output.LogOutput{Format: "Uninstall cancelled."}),
		},
		{
			// The ownership re-check and other-workload guard live in helm.Interface.UninstallCertManager.
			name:          "owned cert-manager uninstall error is returned",
			owned:         ownedCertManager(2),
			assumeYes:     true,
			wantUninstall: true,
			uninstallErr:  lookupErr,
			wantErr:       lookupErr,
			wantWrites: append(append([]any{}, certManagerPlan...),
				output.LogOutput{Format: "Skipping confirmation because --yes flag was provided."},
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			helmMock := helm.NewMockInterface(ctrl)
			promptMock := prompt.NewMockInterface(ctrl)
			outputMock := &output.MockOutput{}
			ctx := t.Context()

			// Strict mocks with no Kubernetes, UninstallRadius, or environment expectations prove that
			// this path never touches Radius, Contour, or Radius data, even with --purge.
			runner := &Runner{
				Helm:        helmMock,
				Output:      outputMock,
				Kubernetes:  kubernetes.NewMockInterface(ctrl),
				Connections: &connections.MockFactory{},
				Prompter:    promptMock,
				KubeContext: "test-context",
				Purge:       true,
				AssumeYes:   tt.assumeYes,
			}

			helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{}, nil)
			helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(tt.owned, tt.ownedErr)
			// A pending release stops the command before it discovers, prompts for, or deletes uninstall leftovers.
			if !errors.Is(tt.ownedErr, pending) {
				helmMock.EXPECT().RadiusUninstallLeftovers(ctx, helm.NewDefaultClusterOptions(), "test-context").Return(nil, nil)
			}
			if tt.promptAnswer != "" {
				promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).
					Return(tt.promptAnswer, nil)
			}
			if tt.wantUninstall {
				helmMock.EXPECT().UninstallCertManager(ctx, helm.NewDefaultClusterOptions(), "test-context", ownedCertManager(2)).
					Return(tt.uninstallErr)
			}

			err := runner.Run(ctx)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantWrites, outputMock.Writes)
		})
	}
}

// A retried uninstall finds no Radius release when the previous uninstall failed after Helm removed it. It must resume
// that cleanup rather than report success.
func Test_Run_NotInstalled_ResumesUninstallCleanup(t *testing.T) {
	leftovers := []helm.UninstallLeftover{
		{Kind: "Secret", Namespace: "radius-system", Name: "radius-apiserver-trust"},
		{Kind: "Secret", Namespace: "radius-system", Name: "ucp-apiserver-tls"},
	}
	deleteErr := errors.New("delete failed")
	tests := []struct {
		name         string
		assumeYes    bool
		promptAnswer string
		leftoversErr error
		deleteErr    error
		wantDelete   bool
		wantErr      string
		wantLastLog  string
	}{
		{name: "resumes with --yes", assumeYes: true, wantDelete: true, wantLastLog: "Finished the previous Radius uninstall."},
		{name: "resumes after confirmation", promptAnswer: prompt.ConfirmYes, wantDelete: true, wantLastLog: "Finished the previous Radius uninstall."},
		{name: "cancelled", promptAnswer: prompt.ConfirmNo, wantLastLog: "Uninstall cancelled."},
		{name: "delete fails", assumeYes: true, deleteErr: deleteErr, wantDelete: true, wantErr: "delete failed"},
		{name: "check fails", assumeYes: true, leftoversErr: errors.New("forbidden"), wantErr: "failed to check for objects that a previous Radius uninstall left: forbidden"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			helmMock := helm.NewMockInterface(ctrl)
			promptMock := prompt.NewMockInterface(ctrl)
			outputMock := &output.MockOutput{}
			ctx := t.Context()
			runner := &Runner{
				Helm:        helmMock,
				Output:      outputMock,
				Kubernetes:  kubernetes.NewMockInterface(ctrl),
				Connections: &connections.MockFactory{},
				Prompter:    promptMock,
				KubeContext: "test-context",
				AssumeYes:   tt.assumeYes,
			}

			helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{}, nil)
			certManagerChecks := 1
			if tt.wantDelete {
				certManagerChecks = 2 // rad checks again after confirmation, before deleting
			}
			helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(certManagerChecks)
			found := leftovers
			if tt.leftoversErr != nil {
				found = nil
			}
			helmMock.EXPECT().RadiusUninstallLeftovers(ctx, helm.NewDefaultClusterOptions(), "test-context").Return(found, tt.leftoversErr)
			if tt.promptAnswer != "" {
				promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).Return(tt.promptAnswer, nil)
			}
			if tt.wantDelete {
				helmMock.EXPECT().DeleteRadiusUninstallLeftovers(ctx, "test-context", leftovers).Return(tt.deleteErr)
			}

			err := runner.Run(ctx)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			writes := outputMock.Writes
			require.Contains(t, writes, output.LogOutput{Format: "- %s", Params: []any{leftovers[0]}})
			require.Equal(t, output.LogOutput{Format: tt.wantLastLog}, writes[len(writes)-1])
		})
	}
}

// When the UCP cleanup fails after Helm removed Radius, --purge still deletes what the user confirmed, because a retry
// finds no release and resumes only the UCP cleanup, never the purge.
func Test_Run_Purge_UCPCleanupFailsAfterHelm(t *testing.T) {
	ctrl := gomock.NewController(t)
	helmMock := helm.NewMockInterface(ctrl)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	ctx := t.Context()
	newRunner := func() *Runner {
		return &Runner{
			Helm:        helmMock,
			Output:      &output.MockOutput{},
			Kubernetes:  k8sMock,
			Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
			KubeContext: "test-context",
			AssumeYes:   true,
			Purge:       true,
		}
	}

	helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil)
	helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2)
	helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
	helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
		Return(&helm.RadiusRemovedError{Err: errors.New("delete failed")})
	expectPurgeRecheck(helmMock)
	k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", kubernetes.CleanupPlan{
		Namespaces:    []string{helm.RadiusSystemNamespace},
		NamespaceUIDs: pinNamespaces(k8sMock, helm.RadiusSystemNamespace),
		APIServices:   []string{ucpAPIServiceName},
		CRDs:          radiusCRDs,
	}).Return(nil)

	require.EqualError(t, newRunner().Run(ctx), "delete failed")

	// The retry resumes only the UCP cleanup; gomock fails the test if it purges again.
	leftovers := []helm.UninstallLeftover{{Kind: "Secret", Namespace: "radius-system", Name: "ucp-apiserver-tls"}}
	helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{}, nil)
	helmMock.EXPECT().RadiusUninstallLeftovers(ctx, helm.NewDefaultClusterOptions(), "test-context").Return(leftovers, nil)
	helmMock.EXPECT().DeleteRadiusUninstallLeftovers(ctx, "test-context", leftovers).Return(nil)
	helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2)

	require.NoError(t, newRunner().Run(ctx))
}

// Purge deletes the namespaces that Radius created for applications, which the Radius API does not list, so a
// reinstall does not find their resources. The plan lists each namespace once.
func Test_Run_Purge_DeletesRadiusCreatedNamespaces(t *testing.T) {
	ctrl := gomock.NewController(t)
	helmMock := helm.NewMockInterface(ctrl)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	outputMock := &output.MockOutput{}
	ctx := t.Context()
	runner := &Runner{
		Helm:        helmMock,
		Output:      outputMock,
		Kubernetes:  k8sMock,
		Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
		KubeContext: "test-context",
		AssumeYes:   true,
		Purge:       true,
	}
	namespaces := []string{helm.RadiusSystemNamespace, "app-a", "app-b"}

	helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil)
	helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2)
	helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
	uids := map[string]types.UID{}
	for _, ns := range namespaces {
		uids[ns] = types.UID(ns + "-uid")
	}
	k8sMock.EXPECT().RadiusCreatedNamespaces(ctx, "test-context").Return(map[string]types.UID{"app-a": uids["app-a"], helm.RadiusSystemNamespace: uids[helm.RadiusSystemNamespace], "app-b": uids["app-b"]}, nil)
	k8sMock.EXPECT().NamespaceUIDs(ctx, "test-context", namespaces).Return(uids, nil)
	helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
	expectPurgeRecheck(helmMock)
	k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", kubernetes.CleanupPlan{
		Namespaces:    namespaces,
		NamespaceUIDs: uids,
		APIServices:   []string{ucpAPIServiceName},
		CRDs:          radiusCRDs,
	}).Return(nil)

	require.NoError(t, runner.Run(ctx))
	require.Contains(t, outputMock.Writes, output.LogOutput{Format: "- Kubernetes namespaces: %s", Params: []any{strings.Join(namespaces, ", ")}})
}

// The namespaces that Radius created are found through Kubernetes, so the purge deletes them even when the Radius API
// cannot list environments.
func Test_Run_Purge_DeletesRadiusCreatedNamespacesWithoutRadiusAPI(t *testing.T) {
	ctrl := gomock.NewController(t)
	helmMock := helm.NewMockInterface(ctrl)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	ctx := t.Context()
	runner := &Runner{
		Helm:        helmMock,
		Output:      &output.MockOutput{},
		Kubernetes:  k8sMock,
		Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
		KubeContext: "test-context",
		AssumeYes:   true,
		Purge:       true,
	}

	helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil)
	helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2)
	helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, errors.New("unreachable"))
	k8sMock.EXPECT().RadiusCreatedNamespaces(ctx, "test-context").Return(map[string]types.UID{"app-a": "app-a-uid"}, nil)
	k8sMock.EXPECT().NamespaceUIDs(ctx, "test-context", []string{helm.RadiusSystemNamespace, "app-a"}).Return(map[string]types.UID{"app-a": "app-a-uid"}, nil)
	helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
	expectPurgeRecheck(helmMock)
	k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, plan kubernetes.CleanupPlan) error {
			require.Equal(t, []string{helm.RadiusSystemNamespace, "app-a"}, plan.Namespaces)
			return nil
		})

	require.NoError(t, runner.Run(ctx))
}

// A namespace that Radius created but that was deleted and recreated, or deleted, before rad pinned the confirmed
// namespaces is not the one Radius created, so the purge never deletes it.
func Test_Run_Purge_SkipsReplacedRadiusCreatedNamespaces(t *testing.T) {
	ctrl := gomock.NewController(t)
	helmMock := helm.NewMockInterface(ctrl)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	outputMock := &output.MockOutput{}
	ctx := t.Context()
	runner := &Runner{
		Helm:        helmMock,
		Output:      outputMock,
		Kubernetes:  k8sMock,
		Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
		KubeContext: "test-context",
		AssumeYes:   true,
		Purge:       true,
	}

	helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil)
	helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2)
	helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
	k8sMock.EXPECT().RadiusCreatedNamespaces(ctx, "test-context").Return(
		map[string]types.UID{"app-a": "app-a-uid", "replaced": "radius-uid", "gone": "gone-uid"}, nil)
	k8sMock.EXPECT().NamespaceUIDs(ctx, "test-context", []string{helm.RadiusSystemNamespace, "app-a", "gone", "replaced"}).Return(
		map[string]types.UID{helm.RadiusSystemNamespace: "system-uid", "app-a": "app-a-uid", "replaced": "user-uid"}, nil)
	helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
	expectPurgeRecheck(helmMock)
	k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", kubernetes.CleanupPlan{
		Namespaces:    []string{helm.RadiusSystemNamespace, "app-a"},
		NamespaceUIDs: map[string]types.UID{helm.RadiusSystemNamespace: "system-uid", "app-a": "app-a-uid"},
		APIServices:   []string{ucpAPIServiceName},
		CRDs:          radiusCRDs,
	}).Return(nil)

	require.NoError(t, runner.Run(ctx))
	require.Contains(t, outputMock.Writes, output.LogOutput{Format: "- Kubernetes namespaces: %s", Params: []any{helm.RadiusSystemNamespace + ", app-a"}})
}

// A failure to list the namespaces that Radius created stops the purge before it changes anything.
func Test_Run_Purge_RadiusCreatedNamespacesFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	helmMock := helm.NewMockInterface(ctrl)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	ctx := t.Context()
	runner := &Runner{
		Helm:        helmMock,
		Output:      &output.MockOutput{},
		Kubernetes:  k8sMock,
		Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
		KubeContext: "test-context",
		AssumeYes:   true,
		Purge:       true,
	}
	listErr := errors.New("forbidden")

	helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil)
	helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
	k8sMock.EXPECT().RadiusCreatedNamespaces(ctx, "test-context").Return(nil, listErr)

	require.ErrorIs(t, runner.Run(ctx), listErr)
}

// When rad refuses the purge after Helm removed Radius, for example because a terminating Pod still mounts a Secret,
// a rerun finds no Radius release and cannot purge. rad does not purge, but says how to finish once the cause is
// resolved, unless the recheck finds that the data may now belong to a new installation.
func Test_Run_Purge_RefusedAfterRadiusRemoved(t *testing.T) {
	for _, reinstalled := range []bool{false, true} {
		t.Run(fmt.Sprintf("reinstalled=%t", reinstalled), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			helmMock := helm.NewMockInterface(ctrl)
			k8sMock := kubernetes.NewMockInterface(ctrl)
			appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
			ctx := t.Context()
			runner := &Runner{
				Helm:        helmMock,
				Output:      &output.MockOutput{},
				Kubernetes:  k8sMock,
				Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
				KubeContext: "test-context",
				AssumeYes:   true,
				Purge:       true,
			}
			refusal := errors.New("cannot purge namespace containing referenced Secret radius-ca: Pod radius-system/ucp-0 still uses it")

			gomock.InOrder(
				helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil),
				helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: reinstalled}, nil),
			)
			if !reinstalled {
				helmMock.EXPECT().CheckRadiusLifecycle(ctx, confirmedPurgeOptions(), "test-context").Return(nil)
			}
			helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2)
			appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
			uids := pinNamespaces(k8sMock, helm.RadiusSystemNamespace)
			helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
			helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).
				Return(&helm.PurgeRefusedAfterRemovalError{Err: refusal})
			// Strict mocks fail the test if rad purges.

			err := runner.Run(ctx)
			require.ErrorIs(t, err, refusal)
			if reinstalled {
				require.ErrorContains(t, err, "Radius was installed again")
				require.NotContains(t, err.Error(), "delete crd")
				return
			}
			require.ErrorContains(t, err, "Resolve the cause above, then")
			require.ErrorContains(t, err, "Rerunning rad uninstall kubernetes --purge finds no Radius release")
			require.ErrorContains(t, err, `kubectl --context "test-context" delete crd `+strings.Join(radiusCRDs, " "))
			require.ErrorContains(t, err, `"preconditions":{"uid":"`+string(uids[helm.RadiusSystemNamespace])+`"}`)
		})
	}
}

// When the purge fails after Helm removed Radius, for example because the kubeconfig selected another context, the
// error says what a retry cannot finish and how to finish it on the original cluster.
func Test_Run_Purge_FailsAfterRadiusRemoved(t *testing.T) {
	for _, kubeContext := range []string{"test-context", ""} {
		t.Run(fmt.Sprintf("context=%q", kubeContext), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			helmMock := helm.NewMockInterface(ctrl)
			k8sMock := kubernetes.NewMockInterface(ctrl)
			appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
			ctx := t.Context()
			runner := &Runner{
				Helm:        helmMock,
				Output:      &output.MockOutput{},
				Kubernetes:  k8sMock,
				Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
				KubeContext: kubeContext,
				AssumeYes:   true,
				Purge:       true,
			}
			resolved := kubeContext
			if kubeContext == "" {
				kubeconfig := filepath.Join(t.TempDir(), "config")
				require.NoError(t, os.WriteFile(kubeconfig, []byte("apiVersion: v1\nkind: Config\n"), 0o600))
				t.Setenv("KUBECONFIG", kubeconfig)
				var err error
				resolved, err = kubernetes.ResolveKubeContext("")
				require.NoError(t, err)
			}
			purgeErr := errors.New(`the kubeconfig selected context "other"`)

			gomock.InOrder(
				helmMock.EXPECT().CheckRadiusInstall(resolved).Return(helm.InstallState{RadiusInstalled: true}, nil),
				helmMock.EXPECT().CheckRadiusInstall(resolved).Return(helm.InstallState{}, nil),
			)
			helmMock.EXPECT().CheckRadiusLifecycle(ctx, confirmedPurgeOptions(), resolved).Return(nil)
			helmMock.EXPECT().CertManagerInstalledByRad(resolved).Return(helm.CertManagerRelease{}, nil).Times(2)
			appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
			k8sMock.EXPECT().RadiusCreatedNamespaces(ctx, resolved).Return(nil, nil)
			k8sMock.EXPECT().NamespaceUIDs(ctx, resolved, gomock.Any()).Return(map[string]types.UID{}, nil)
			helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), resolved, helm.CertManagerRelease{}).Return(nil)
			helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), resolved, helm.CertManagerRelease{}).Return(nil)
			k8sMock.EXPECT().PerformRadiusCleanup(ctx, resolved, gomock.Any()).Return(purgeErr)

			err := runner.Run(ctx)
			require.ErrorIs(t, err, purgeErr)
			require.ErrorContains(t, err, "Rerunning rad uninstall kubernetes --purge finds no Radius release")
			if kubeContext == "" {
				require.ErrorContains(t, err, "explicitly select and verify that cluster")
				require.ErrorContains(t, err, "kubectl delete apiservice v1alpha3.api.ucp.dev --ignore-not-found")
			} else {
				require.ErrorContains(t, err, `kubectl --context "test-context" delete apiservice v1alpha3.api.ucp.dev --ignore-not-found; `)
				require.ErrorContains(t, err, `kubectl --context "test-context" delete crd `+strings.Join(radiusCRDs, " "))
			}
			// radius-system did not exist when the user confirmed, so it is not the confirmed data.
			require.NotContains(t, err.Error(), "namespace")
		})
	}
}

// A namespace that Kubernetes kept because it replaced the confirmed one is never offered for deletion, while the
// confirmed namespace that rad could not delete is offered only with its confirmed UID as a precondition.
func Test_Run_Purge_KeepsReplacedNamespaceInGuidance(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replaced), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			helmMock := helm.NewMockInterface(ctrl)
			k8sMock := kubernetes.NewMockInterface(ctrl)
			appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
			ctx := t.Context()
			runner := &Runner{
				Helm:        helmMock,
				Output:      &output.MockOutput{},
				Kubernetes:  k8sMock,
				Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
				KubeContext: "test-context",
				AssumeYes:   true,
				Purge:       true,
			}
			purgeErr := errors.New("namespace deletion timed out")
			if replaced {
				purgeErr = &kubernetes.NamespaceReplacedError{Namespace: helm.RadiusSystemNamespace, Err: errors.New("UID precondition failed")}
			}

			gomock.InOrder(
				helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil),
				helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{}, nil),
			)
			helmMock.EXPECT().CheckRadiusLifecycle(ctx, confirmedPurgeOptions(), "test-context").Return(nil)
			helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2)
			appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
			pinNamespaces(k8sMock, helm.RadiusSystemNamespace)
			helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
			helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil)
			k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", gomock.Any()).Return(errors.Join(errors.New("apiservice"), purgeErr))

			err := runner.Run(ctx)
			require.ErrorIs(t, err, purgeErr)
			require.NotContains(t, err.Error(), "delete namespace")
			rawDelete := "delete --raw /api/v1/namespaces/radius-system"
			if replaced {
				require.NotContains(t, err.Error(), rawDelete)
				require.ErrorContains(t, err, "rad kept namespaces radius-system because they were replaced after you confirmed them")
			} else {
				require.ErrorContains(t, err, `"preconditions":{"uid":"radius-system-uid"}`)
				require.ErrorContains(t, err, rawDelete)
			}
		})
	}
}

func Test_Run_PendingCertManagerStopsBeforeChanges(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(fmt.Sprintf("purge=%t", purge), func(t *testing.T) {
			client := helm.NewMockInterface(gomock.NewController(t))
			client.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil)
			pending := &helm.PendingCertManagerReleaseError{ErrorMessage: clierrors.Message("revision 2 is pending-upgrade")}
			client.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, pending)
			runner := &Runner{Helm: client, Output: &output.MockOutput{}, KubeContext: "test-context", Purge: purge, AssumeYes: true}
			require.ErrorIs(t, runner.Run(t.Context()), pending)
		})
	}
}

// A Helm operation can start on cert-manager while the user confirms a purge. The recheck must stop the command before
// it deletes environments or uninstalls Radius.
func Test_Run_Purge_CertManagerBecomesPendingDuringConfirmation(t *testing.T) {
	ctrl := gomock.NewController(t)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	k8sMock.EXPECT().RadiusCreatedNamespaces(gomock.Any(), "test-context").Return(nil, nil)
	k8sMock.EXPECT().NamespaceUIDs(gomock.Any(), "test-context", gomock.Any()).Return(map[string]types.UID{}, nil)
	client := helm.NewMockInterface(ctrl)
	promptMock := prompt.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	ctx := t.Context()
	pending := &helm.PendingCertManagerReleaseError{ErrorMessage: clierrors.Message("revision 3 is pending-upgrade")}
	envs := purgeEnvironments()

	gomock.InOrder(
		client.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(ownedCertManager(2), nil),
		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).Return(prompt.ConfirmYes, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, pending),
	)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(envs, nil)
	runner := &Runner{
		Helm:        client,
		Output:      &output.MockOutput{},
		Kubernetes:  k8sMock,
		Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
		Prompter:    promptMock,
		KubeContext: "test-context",
		Purge:       true,
	}
	// Strict mocks fail the test on any DeleteEnvironment, UninstallRadius, or Kubernetes cleanup call.
	require.ErrorIs(t, runner.Run(ctx), pending)
}

// A cert-manager revision can settle, or another installation can replace the release, while the user confirms a
// purge. The user confirmed the earlier release, so the recheck must stop the command before it deletes environments
// or uninstalls Radius.
func Test_Run_Purge_CertManagerChangesDuringConfirmation(t *testing.T) {
	replaced := helm.CertManagerRelease{Revision: 2, StorageUID: "reinstalled"}
	tests := []struct {
		name    string
		current helm.CertManagerRelease
		wantErr string
	}{
		{name: "revision settled", current: ownedCertManager(3), wantErr: "changed from revision 2 to 3 while rad checked it"},
		{name: "release reinstalled at the same revision", current: replaced, wantErr: "was replaced by another installation at revision 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			client := helm.NewMockInterface(ctrl)
			promptMock := prompt.NewMockInterface(ctrl)
			appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
			ctx := t.Context()
			k8sMock := kubernetes.NewMockInterface(ctrl)
			k8sMock.EXPECT().RadiusCreatedNamespaces(gomock.Any(), "test-context").Return(nil, nil)
			k8sMock.EXPECT().NamespaceUIDs(gomock.Any(), "test-context", gomock.Any()).Return(map[string]types.UID{}, nil)

			gomock.InOrder(
				client.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil),
				client.EXPECT().CertManagerInstalledByRad("test-context").Return(ownedCertManager(2), nil),
				promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).Return(prompt.ConfirmYes, nil),
				client.EXPECT().CertManagerInstalledByRad("test-context").Return(tt.current, nil),
			)
			appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(purgeEnvironments(), nil)
			runner := &Runner{
				Helm:        client,
				Output:      &output.MockOutput{},
				Kubernetes:  k8sMock,
				Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
				Prompter:    promptMock,
				KubeContext: "test-context",
				Purge:       true,
			}
			// Strict mocks fail the test on any DeleteEnvironment, UninstallRadius, or Kubernetes cleanup call.
			require.ErrorContains(t, runner.Run(ctx), tt.wantErr)
		})
	}
}

// The plan found a cert-manager that rad installed and the user confirmed its removal. When the recheck after
// confirmation fails, rad cannot tell what it would remove, so it must stop before it deletes environments.
func Test_Run_Purge_CertManagerRecheckFailsAfterConfirmation(t *testing.T) {
	ctrl := gomock.NewController(t)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	k8sMock.EXPECT().RadiusCreatedNamespaces(gomock.Any(), "test-context").Return(nil, nil)
	k8sMock.EXPECT().NamespaceUIDs(gomock.Any(), "test-context", gomock.Any()).Return(map[string]types.UID{}, nil)
	client := helm.NewMockInterface(ctrl)
	promptMock := prompt.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	ctx := t.Context()
	lookupErr := errors.New("release storage unavailable")

	gomock.InOrder(
		client.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(ownedCertManager(2), nil),
		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).Return(prompt.ConfirmYes, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, lookupErr),
	)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(purgeEnvironments(), nil)
	runner := &Runner{
		Helm:        client,
		Output:      &output.MockOutput{},
		Kubernetes:  k8sMock,
		Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
		Prompter:    promptMock,
		KubeContext: "test-context",
		Purge:       true,
	}
	// Strict mocks fail the test on any DeleteEnvironment, UninstallRadius, or Kubernetes cleanup call.
	err := runner.Run(ctx)
	require.ErrorIs(t, err, lookupErr)
	require.ErrorContains(t, err, "rad has not changed the cluster")
	require.ErrorContains(t, err, `retry the same rad command with --kubecontext "test-context"`)
}

// Another installation can replace the cert-manager release that rad installed while the user confirms the resumed
// cleanup of a previous uninstall. The user confirmed the earlier release, so the recheck must stop the command before
// it deletes the leftover objects.
func Test_Run_NotInstalled_CertManagerReplacedDuringConfirmation(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := helm.NewMockInterface(ctrl)
	promptMock := prompt.NewMockInterface(ctrl)
	ctx := t.Context()
	leftovers := []helm.UninstallLeftover{{Kind: "Secret", Namespace: "radius-system", Name: "ucp-apiserver-tls"}}

	gomock.InOrder(
		client.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{}, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(ownedCertManager(1), nil),
		client.EXPECT().RadiusUninstallLeftovers(ctx, helm.NewDefaultClusterOptions(), "test-context").Return(leftovers, nil),
		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).Return(prompt.ConfirmYes, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{Revision: 1, StorageUID: "reinstalled"}, nil),
	)
	runner := &Runner{
		Helm:        client,
		Output:      &output.MockOutput{},
		Kubernetes:  kubernetes.NewMockInterface(ctrl),
		Connections: &connections.MockFactory{},
		Prompter:    promptMock,
		KubeContext: "test-context",
	}
	// Strict mocks fail the test on any DeleteRadiusUninstallLeftovers or UninstallCertManager call.
	require.ErrorContains(t, runner.Run(ctx), "was replaced by another installation at revision 1")
}

// A Helm operation can start on cert-manager while the user confirms the resumed cleanup of a previous uninstall. The
// recheck must stop the command before it deletes the leftover objects.
func Test_Run_NotInstalled_CertManagerBecomesPendingDuringConfirmation(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := helm.NewMockInterface(ctrl)
	promptMock := prompt.NewMockInterface(ctrl)
	ctx := t.Context()
	pending := &helm.PendingCertManagerReleaseError{ErrorMessage: clierrors.Message("revision 3 is pending-upgrade")}
	leftovers := []helm.UninstallLeftover{{Kind: "Secret", Namespace: "radius-system", Name: "ucp-apiserver-tls"}}

	gomock.InOrder(
		client.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{}, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(ownedCertManager(2), nil),
		client.EXPECT().RadiusUninstallLeftovers(ctx, helm.NewDefaultClusterOptions(), "test-context").Return(leftovers, nil),
		promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).Return(prompt.ConfirmYes, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, pending),
	)
	runner := &Runner{
		Helm:        client,
		Output:      &output.MockOutput{},
		Kubernetes:  kubernetes.NewMockInterface(ctrl),
		Connections: &connections.MockFactory{},
		Prompter:    promptMock,
		KubeContext: "test-context",
	}
	// Strict mocks fail the test on any DeleteRadiusUninstallLeftovers or UninstallCertManager call.
	require.ErrorIs(t, runner.Run(ctx), pending)
}

// UninstallRadius refuses an unfinished certificate bootstrap, so the purge must run the same read-only guards before it
// deletes environments that the refused uninstall cannot restore.
func Test_Run_Purge_UninstallPreflightStopsBeforeEnvironmentDeletion(t *testing.T) {
	ctrl := gomock.NewController(t)
	k8sMock := kubernetes.NewMockInterface(ctrl)
	k8sMock.EXPECT().RadiusCreatedNamespaces(gomock.Any(), "test-context").Return(nil, nil)
	k8sMock.EXPECT().NamespaceUIDs(gomock.Any(), "test-context", gomock.Any()).Return(map[string]types.UID{}, nil)
	client := helm.NewMockInterface(ctrl)
	appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
	ctx := t.Context()
	refused := errors.New("finish the initial certificate installation before changing the release")
	envs := []corerpv20231001.EnvironmentResource{{ID: new("/planes/radius/local/resourceGroups/test/providers/Applications.Core/environments/test-env"), Name: new("test-env")}}

	gomock.InOrder(
		client.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true, RadiusBootstrapPending: true}, nil),
		client.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2),
		client.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(refused),
	)
	appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(envs, nil)
	runner := &Runner{
		Helm:        client,
		Output:      &output.MockOutput{},
		Kubernetes:  k8sMock,
		Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
		KubeContext: "test-context",
		AssumeYes:   true,
		Purge:       true,
	}
	// Strict mocks fail the test on any DeleteEnvironment, UninstallRadius, or Kubernetes cleanup call.
	require.ErrorIs(t, runner.Run(ctx), refused)
}

// UninstallRadius releases the identity operation Lease before the purge, so the purge must recheck that no install
// started in the pinned namespace, whose UID precondition still matches.
func Test_Run_Purge_RechecksBeforeNamespaceDeletion(t *testing.T) {
	refused := errors.New("finish the initial certificate installation before changing the release")
	tests := []struct {
		name      string
		installed bool
		guardErr  error
		wantErr   string
	}{
		{name: "release reinstalled", installed: true, wantErr: "Radius was installed again"},
		{name: "bootstrap started", guardErr: refused, wantErr: "not purging: " + refused.Error()},
		{name: "no unfinished lifecycle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			helmMock := helm.NewMockInterface(ctrl)
			k8sMock := kubernetes.NewMockInterface(ctrl)
			appManagementClient := clients.NewMockApplicationsManagementClient(ctrl)
			ctx := t.Context()

			uids := pinNamespaces(k8sMock, helm.RadiusSystemNamespace)
			gomock.InOrder(
				helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: true}, nil),
				helmMock.EXPECT().CertManagerInstalledByRad("test-context").Return(helm.CertManagerRelease{}, nil).Times(2),
				helmMock.EXPECT().CheckRadiusUninstall(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil),
				helmMock.EXPECT().UninstallRadius(ctx, confirmedPurgeOptions(), "test-context", helm.CertManagerRelease{}).Return(nil),
				helmMock.EXPECT().CheckRadiusInstall("test-context").Return(helm.InstallState{RadiusInstalled: tt.installed}, nil),
			)
			if !tt.installed {
				// The recheck runs only the Radius guards, so a pending cert-manager can neither block nor hide them.
				helmMock.EXPECT().CheckRadiusLifecycle(ctx, confirmedPurgeOptions(), "test-context").Return(tt.guardErr)
			}
			appManagementClient.EXPECT().ListEnvironmentsAll(ctx).Return(nil, nil)
			if tt.wantErr == "" {
				k8sMock.EXPECT().PerformRadiusCleanup(ctx, "test-context", kubernetes.CleanupPlan{
					Namespaces:    []string{helm.RadiusSystemNamespace},
					NamespaceUIDs: uids,
					APIServices:   []string{ucpAPIServiceName},
					CRDs:          radiusCRDs,
				}).Return(nil)
			}
			runner := &Runner{
				Helm:        helmMock,
				Output:      &output.MockOutput{},
				Kubernetes:  k8sMock,
				Connections: &connections.MockFactory{ApplicationsManagementClient: appManagementClient},
				KubeContext: "test-context",
				AssumeYes:   true,
				Purge:       true,
			}

			err := runner.Run(ctx)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			// Strict mocks fail the test on any PerformRadiusCleanup call.
			require.ErrorContains(t, err, tt.wantErr)
			// A refusal protects what remains, so it must not tell the user to delete it by hand.
			require.NotContains(t, err.Error(), "kubectl")
			require.NotContains(t, err.Error(), "delete what remains")
		})
	}
}

func Test_Run_PinsCurrentContextAcrossConfirmation(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	writeConfig := func(current string) {
		content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: a
  cluster: {server: "https://a.invalid"}
- name: b
  cluster: {server: "https://b.invalid"}
contexts:
- name: ctx-a
  context: {cluster: a, user: u}
- name: ctx-b
  context: {cluster: b, user: u}
users:
- name: u
  user: {}
current-context: %s
`, current)
		require.NoError(t, os.WriteFile(kubeconfig, []byte(content), 0o600))
	}
	writeConfig("ctx-a")
	t.Setenv("KUBECONFIG", kubeconfig)

	ctrl := gomock.NewController(t)
	helmMock := helm.NewMockInterface(ctrl)
	promptMock := prompt.NewMockInterface(ctrl)
	ctx := t.Context()
	runner := &Runner{
		Helm:        helmMock,
		Output:      &output.MockOutput{},
		Connections: &connections.MockFactory{},
		Prompter:    promptMock,
	}

	helmMock.EXPECT().CheckRadiusInstall("ctx-a").
		Return(helm.InstallState{RadiusInstalled: true, RadiusVersion: "test-version"}, nil)
	helmMock.EXPECT().CertManagerInstalledByRad("ctx-a").Return(helm.CertManagerRelease{}, nil)
	promptMock.EXPECT().GetListInput([]string{prompt.ConfirmNo, prompt.ConfirmYes}, gomock.Any()).
		DoAndReturn(func([]string, string) (string, error) {
			// The user switches clusters in another terminal while the prompt waits.
			writeConfig("ctx-b")
			return prompt.ConfirmYes, nil
		})
	helmMock.EXPECT().UninstallRadius(ctx, helm.NewDefaultClusterOptions(), "ctx-a", helm.CertManagerRelease{}).Return(nil)

	require.NoError(t, runner.Run(ctx))
}

// ownedCertManager returns the cert-manager release that rad installed at revision.
func ownedCertManager(revision int) helm.CertManagerRelease {
	return helm.CertManagerRelease{Revision: revision, StorageUID: types.UID(fmt.Sprintf("cert-manager-v%d", revision))}
}

// purgeEnvironments returns an environment that --purge would delete, so tests that stop before deletion prove that
// the stop, not a missing namespace, kept the environment.
func purgeEnvironments() []corerpv20231001.EnvironmentResource {
	return []corerpv20231001.EnvironmentResource{{
		ID:   new("/planes/radius/local/resourceGroups/test/providers/Applications.Core/environments/test-env"),
		Name: new("test-env"),
		Properties: &corerpv20231001.EnvironmentProperties{
			Compute: &corerpv20231001.KubernetesCompute{Kind: new("Kubernetes"), Namespace: new("testenv-ns")},
		},
	}}
}

// pinNamespaces expects the runner to read the UIDs of namespaces before the user confirms the purge, and returns the
// UIDs the purge must carry to the cleanup.
func pinNamespaces(k8sMock *kubernetes.MockInterface, namespaces ...string) map[string]types.UID {
	uids := map[string]types.UID{}
	for _, ns := range namespaces {
		uids[ns] = types.UID(ns + "-uid")
	}
	k8sMock.EXPECT().RadiusCreatedNamespaces(gomock.Any(), "test-context").Return(nil, nil)
	k8sMock.EXPECT().NamespaceUIDs(gomock.Any(), "test-context", namespaces).Return(uids, nil)
	return uids
}
