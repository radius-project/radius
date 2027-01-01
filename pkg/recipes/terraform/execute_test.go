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

package terraform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	reflect "reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-exec/tfexec"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/kubernetesclient/kubernetesclientprovider"
	dm "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/paramresolver"
	"github.com/radius-project/radius/pkg/recipes/terraform/config"
	"github.com/radius-project/radius/pkg/recipes/terraform/config/backends"
	"github.com/radius-project/radius/pkg/retry"
	goretry "github.com/sethvargo/go-retry"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	terraformGetTestHelper = "RADIUS_TERRAFORM_GET_TEST_HELPER"
	terraformCommandLog    = "RADIUS_TERRAFORM_COMMAND_LOG"
)

func TestMain(m *testing.M) {
	exitCode := 0
	if os.Getenv(terraformGetTestHelper) == "1" {
		if err := runTerraformTestHelper(); err != nil {
			fmt.Fprintf(os.Stderr, "terraform test helper failed: %v\n", err)
			exitCode = 1
		}
	} else {
		// The tests run this binary as a fake terraform, many times per test. Under -race, every run
		// sleeps 1s at exit by default, which made this package take minutes. The race runtime of
		// this process has already read GORACE, so this only changes the fake terraform runs. A later
		// GORACE option overrides an earlier one, and the options already set are kept.
		raceOptions := strings.TrimSpace(os.Getenv("GORACE") + " atexit_sleep_ms=0")
		if err := os.Setenv("GORACE", raceOptions); err != nil {
			fmt.Fprintf(os.Stderr, "setting GORACE: %v\n", err)
			os.Exit(1) //nolint:forbidigo // This is OK inside the TestMain function.
		}
		exitCode = m.Run()
	}

	os.Exit(exitCode) //nolint:forbidigo // This is OK inside the TestMain function.
}

func runTerraformTestHelper() error {
	if os.Getenv(terraformBackendSnapshots) != "" {
		if err := recordBackendTestExecution(); err != nil {
			return err
		}
	}
	if commandLog := os.Getenv(terraformCommandLog); commandLog != "" && len(os.Args) > 1 {
		file, err := os.OpenFile(commandLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return fmt.Errorf("opening command log: %w", err)
		}
		if _, err := file.WriteString(os.Args[1] + "\n"); err != nil {
			_ = file.Close()
			return fmt.Errorf("writing command log: %w", err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("closing command log: %w", err)
		}
	}

	moduleDir := filepath.Join(".terraform", "modules", "test-recipe")
	if err := os.MkdirAll(moduleDir, 0755); err != nil {
		return fmt.Errorf("creating test module directory: %w", err)
	}
	if err := os.WriteFile(
		filepath.Join(moduleDir, "outputs.tf"),
		[]byte(`output "endpoint" { value = "declared" }`),
		0644); err != nil {
		return fmt.Errorf("writing test module outputs: %w", err)
	}
	if provider := os.Getenv("RADIUS_TERRAFORM_REQUIRED_PROVIDER"); provider != "" {
		content := fmt.Sprintf("terraform {\n required_providers {\n %s = {\n source = \"hashicorp/%s\"\n", provider, provider)
		if alias := os.Getenv("RADIUS_TERRAFORM_PROVIDER_ALIAS"); alias != "" {
			content += fmt.Sprintf(" configuration_aliases = [%s.%s]\n", provider, alias)
		}
		content += " }\n }\n}\n"
		if err := os.WriteFile(filepath.Join(moduleDir, "providers.tf"), []byte(content), 0600); err != nil {
			return err
		}
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version":
			fmt.Fprint(os.Stdout, `{"terraform_version":"1.15.8","platform":"test","provider_selections":{}}`)
		case "show":
			fmt.Fprint(os.Stdout, `{"format_version":"1.0","terraform_version":"1.15.8","values":{"outputs":{"endpoint":{"value":"declared","type":"string","sensitive":false}}}}`)
		}
	}
	return nil
}

func TestRetryTerraformInitRetriesTransientProviderDiscoveryFailure(t *testing.T) {
	retryer := retry.NewRetryer(&retry.RetryConfig{
		BackoffStrategy: goretry.WithMaxRetries(2, goretry.NewConstant(time.Nanosecond)),
	})

	attempts := 0
	err := retryTerraformInit(t.Context(), retryer, func(context.Context) error {
		attempts++
		if attempts < 3 {
			return errors.New("failed to\nrequest discovery document: Client.Timeout\nexceeded while awaiting headers")
		}

		return nil
	})

	require.NoError(t, err)
	require.Equal(t, 3, attempts)
}

func TestRetryTerraformInitDoesNotRetryPermanentFailure(t *testing.T) {
	retryer := retry.NewRetryer(&retry.RetryConfig{
		BackoffStrategy: goretry.WithMaxRetries(2, goretry.NewConstant(time.Nanosecond)),
	})

	attempts := 0
	expectedErr := fmt.Errorf("failed to query available provider packages: provider does not exist")
	err := retryTerraformInit(t.Context(), retryer, func(context.Context) error {
		attempts++
		return expectedErr
	})

	require.ErrorIs(t, err, expectedErr)
	require.Equal(t, 1, attempts)
}

func TestRetryTerraformInitDoesNotRetryCancellation(t *testing.T) {
	retryer := retry.NewRetryer(&retry.RetryConfig{
		BackoffStrategy: goretry.WithMaxRetries(2, goretry.NewConstant(time.Nanosecond)),
	})

	attempts := 0
	expectedErr := fmt.Errorf("failed to request discovery document: %w", context.Canceled)
	err := retryTerraformInit(t.Context(), retryer, func(context.Context) error {
		attempts++
		return expectedErr
	})

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, attempts)
}

func TestIsTransientTerraformInitError(t *testing.T) {
	tests := []struct {
		name      string
		signature string
	}{
		{name: "client timeout", signature: "Client.Timeout exceeded"},
		{name: "context deadline", signature: "context deadline exceeded"},
		{name: "connection refused", signature: "connection refused"},
		{name: "connection reset", signature: "connection reset"},
		{name: "DNS failure", signature: "no such host"},
		{name: "temporary DNS failure", signature: "temporary failure in name resolution"},
		{name: "TLS timeout", signature: "TLS handshake timeout"},
		{name: "truncated response", signature: "unexpected EOF"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := errors.New("failed to request discovery document: " + tc.signature)
			require.True(t, isTransientTerraformInitError(err))
		})
	}
}

func TestDeleteSkipsOutputMappingValidation(t *testing.T) {
	globalDir := t.TempDir()
	t.Setenv("TERRAFORM_TEST_GLOBAL_DIR", globalDir)
	t.Setenv(terraformGetTestHelper, "1")
	commandLog := filepath.Join(t.TempDir(), "terraform-commands.log")
	t.Setenv(terraformCommandLog, commandLog)

	require.NoError(t, os.Symlink(os.Args[0], filepath.Join(globalDir, "terraform")))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, ".terraform-ready"), nil, 0644))

	globalTerraformMutex.Lock()
	previousGlobalTerraformReady := globalTerraformReady
	globalTerraformReady = true
	globalTerraformMutex.Unlock()
	t.Cleanup(func() {
		globalTerraformMutex.Lock()
		globalTerraformReady = previousGlobalTerraformReady
		globalTerraformMutex.Unlock()
	})

	resourceRecipe := &recipes.ResourceMetadata{
		Name:          "widget",
		ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/widgets/widget",
		EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/test-env",
	}
	kubernetesClient := fake.NewSimpleClientset()
	kubernetesClient.Fake.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAction := action.(k8stesting.GetAction)
		return true, &corev1.Secret{
			Name:      getAction.GetName(),
			Namespace: backends.RadiusNamespace,
		}, nil
	})
	kubernetesClient.Fake.PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	kubernetesClients := kubernetesclientprovider.KubernetesClientProvider{}
	kubernetesClients.SetClientGoClient(kubernetesClient)

	e := executor{kubernetesClients: kubernetesClients}
	err := e.Delete(t.Context(), Options{
		RootDir:   t.TempDir(),
		EnvConfig: &recipes.Configuration{},
		EnvRecipe: &recipes.EnvironmentDefinition{
			Name:         "test-recipe",
			TemplatePath: "test/module/source",
			ResourceType: "Test.Resources/widgets",
			Outputs:      map[string]string{"host": "missing"},
		},
		ResourceRecipe: resourceRecipe,
	})
	require.NoError(t, err)

	commands, err := os.ReadFile(commandLog)
	require.NoError(t, err)
	require.Contains(t, string(commands), "destroy\n")
}

func TestGenerateConfig(t *testing.T) {
	configTests := []struct {
		name       string
		workingDir string
		opts       Options
		err        string
	}{
		{
			name: "empty recipe name error",
			opts: Options{
				EnvRecipe: &recipes.EnvironmentDefinition{
					TemplatePath: "test/module/source",
				},
				ResourceRecipe: &recipes.ResourceMetadata{
					ConnectedResourcesProperties: map[string]recipes.ConnectedResource{
						"conn1": {
							ID:   "/planes/radius/local/resourceGroups/radius-test-rg/providers/Applications.Datastores/redis/redis",
							Name: "redis",
							Type: "Applications.Datastores/redis",
							Properties: map[string]any{
								"dbName": "db",
							},
						},
					},
				},
			},
			err: ErrRecipeNameEmpty.Error(),
		},
	}

	for _, tc := range configTests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.workingDir == "" {
				tc.workingDir = t.TempDir()
			}
			tf, err := tfexec.NewTerraform(tc.workingDir, filepath.Join(tc.workingDir, "terraform"))
			require.NoError(t, err)

			e := executor{}
			_, err = e.generateConfig(ctx, tf, tc.opts, backends.CloudBackendAuth{}, requireValidOutputMappings, strictParameterResolution)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestKubernetesBackendStateIdentity(t *testing.T) {
	const currentSuffix = "09ed17eb3264f9613cc5cdee1a9c01e3765da963"
	const legacySuffix = "3e4dc89bbe6e3ad3b17e413b3f776184a6d3c75f"
	currentName, legacyName := backends.KubernetesBackendNamePrefix+currentSuffix, backends.KubernetesBackendNamePrefix+legacySuffix
	for _, tt := range []struct {
		name        string
		current     bool
		legacy      bool
		failLookup  string
		failDestroy bool
	}{
		{name: "current", current: true},
		{name: "legacy", legacy: true},
		{name: "both prefer current", current: true, legacy: true},
		{name: "failed destroy preserves legacy state", legacy: true, failDestroy: true},
		{name: "current lookup error", failLookup: currentName},
		{name: "legacy lookup error", failLookup: legacyName},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snapshotsPath := installBackendTestTerraform(t)
			t.Setenv("KUBERNETES_SERVICE_HOST", "")
			t.Setenv("KUBERNETES_SERVICE_PORT", "")
			options := Options{
				RootDir:   t.TempDir(),
				EnvConfig: &recipes.Configuration{},
				EnvRecipe: &recipes.EnvironmentDefinition{Name: "test-recipe", TemplatePath: "test/module/source"},
				ResourceRecipe: &recipes.ResourceMetadata{
					Name:          "widget",
					ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/extenders/widget",
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/env",
				},
			}
			kube := fake.NewClientset()
			for name, exists := range map[string]bool{currentName: tt.current, legacyName: tt.legacy} {
				if exists {
					_, err := kube.CoreV1().Secrets(backends.RadiusNamespace).Create(t.Context(), &corev1.Secret{
						Name: name, Namespace: backends.RadiusNamespace,
						Data: map[string][]byte{"tfstate": []byte("existing-state")},
					}, metav1.CreateOptions{})
					require.NoError(t, err)
				}
			}
			kube.ClearActions()
			failure := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, tt.failLookup, errors.New("denied"))
			kube.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.(k8stesting.GetAction).GetName() == tt.failLookup {
					return true, nil, failure
				}
				return false, nil, nil
			})
			provider := kubernetesclientprovider.KubernetesClientProvider{}
			provider.SetClientGoClient(kube)
			e := executor{kubernetesClients: provider}
			_, err := e.Deploy(t.Context(), options)
			if tt.failLookup != "" {
				require.ErrorIs(t, err, failure)
				require.ErrorIs(t, e.Delete(t.Context(), options), failure)
				for _, snapshot := range readBackendSnapshots(t, snapshotsPath) {
					require.NotContains(t, []string{"init", "apply", "destroy"}, snapshot.Command)
				}
				for _, action := range kube.Actions() {
					require.True(t, action.Matches("get", "secrets"))
				}
				return
			}
			require.NoError(t, err)
			_, err = e.Deploy(t.Context(), options)
			require.NoError(t, err)
			if tt.failDestroy {
				t.Setenv("RADIUS_TERRAFORM_FAIL_COMMAND", "destroy")
				require.ErrorContains(t, e.Delete(t.Context(), options), "terraform destroy failure")
			} else {
				require.NoError(t, e.Delete(t.Context(), options))
			}

			selectedSuffix, selectedName := currentSuffix, currentName
			if !tt.current {
				selectedSuffix, selectedName = legacySuffix, legacyName
			}
			var commands []string
			for _, snapshot := range readBackendSnapshots(t, snapshotsPath) {
				if snapshot.Command != "init" && snapshot.Command != "apply" && snapshot.Command != "destroy" {
					continue
				}
				var cfg config.TerraformConfig
				require.NoError(t, json.Unmarshal(snapshot.Config, &cfg))
				require.NotNil(t, cfg.Terraform)
				backend, ok := cfg.Terraform.Backend[backends.BackendKubernetes].(map[string]any)
				require.True(t, ok)
				require.Equal(t, selectedSuffix, backend["secret_suffix"])
				require.Equal(t, backends.RadiusNamespace, backend["namespace"])
				if snapshot.Command != "init" {
					commands = append(commands, snapshot.Command)
				}
			}
			require.Equal(t, []string{"apply", "apply", "destroy"}, commands)

			var reads, lockReads, deletes []string
			for _, action := range kube.Actions() {
				require.Equal(t, backends.RadiusNamespace, action.GetNamespace())
				switch {
				case action.Matches("get", "secrets"):
					reads = append(reads, action.(k8stesting.GetAction).GetName())
				case action.Matches("get", "leases"):
					lockReads = append(lockReads, action.(k8stesting.GetAction).GetName())
				case action.Matches("delete", "secrets"):
					deletes = append(deletes, action.(k8stesting.DeleteAction).GetName())
				default:
					t.Fatalf("unexpected state operation: %s %s", action.GetVerb(), action.GetResource().Resource)
				}
			}
			var expectedReads []string
			for i := range 3 {
				if i == 2 {
					// Before it configures providers, the delete checks that a state exists, legacy name first.
					expectedReads = append(expectedReads, legacyName)
					if !tt.legacy {
						expectedReads = append(expectedReads, currentName)
					}
				}
				expectedReads = append(expectedReads, currentName)
				if !tt.current {
					expectedReads = append(expectedReads, legacyName)
				}
				expectedReads = append(expectedReads, selectedName)
			}
			var expectedLockReads []string
			if tt.current && !tt.failDestroy {
				// After the destroy, the delete checks whether the current state is a copy of the legacy state, or was
				// found under both names by a committed move, which its tombstone records.
				expectedReads = append(expectedReads, currentName)
				expectedLockReads = append(expectedLockReads, "lock-"+legacyName)
			}
			require.Equal(t, expectedReads, reads, "apply validation and pre-destroy checks must use the resolved name")
			require.Equal(t, expectedLockReads, lockReads)
			if tt.failDestroy {
				require.Empty(t, deletes)
			} else {
				require.Equal(t, []string{selectedName}, deletes)
			}
			remaining, err := kube.CoreV1().Secrets(backends.RadiusNamespace).List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			if tt.failDestroy || (tt.current && tt.legacy) {
				require.Len(t, remaining.Items, 1)
				require.Equal(t, legacyName, remaining.Items[0].Name)
				require.Equal(t, []byte("existing-state"), remaining.Items[0].Data["tfstate"])
			} else {
				require.Empty(t, remaining.Items)
			}
		})
	}
}

// TestDeleteUsesMovedState covers a delete that resolves the legacy state name just before the SHA-256 migration moves
// the state to its current name. The delete must destroy the resources recorded in the moved state rather than treat
// the state as missing and orphan them.
// TestDeleteWithoutStateSkipsProviderConfiguration covers deleting a resource whose recipe never created Terraform
// state, such as one whose deploy failed because enforce has no azurerm credentials. Nothing can be destroyed, so the
// delete must succeed without configuring providers; a resource with state still fails closed.
func TestDeleteWithoutStateSkipsProviderConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withState bool
	}{
		{name: "no state", withState: false},
		{name: "state exists", withState: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installBackendTestTerraform(t)
			commandLog := filepath.Join(t.TempDir(), "terraform-commands.log")
			t.Setenv(terraformCommandLog, commandLog)
			t.Setenv("RADIUS_TERRAFORM_REQUIRED_PROVIDER", "azurerm")
			t.Setenv("KUBERNETES_SERVICE_HOST", "")
			t.Setenv("KUBERNETES_SERVICE_PORT", "")

			resourceRecipe := &recipes.ResourceMetadata{
				Name:          "widget",
				ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/extenders/widget",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/env",
			}
			kube := fake.NewClientset()
			if tc.withState {
				current, _, err := backends.SecretSuffixes(resourceRecipe)
				require.NoError(t, err)
				_, err = kube.CoreV1().Secrets(backends.RadiusNamespace).Create(t.Context(), &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: backends.KubernetesBackendNamePrefix + current, Namespace: backends.RadiusNamespace},
					Data:       map[string][]byte{"tfstate": []byte("existing-state")},
				}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			provider := kubernetesclientprovider.KubernetesClientProvider{}
			provider.SetClientGoClient(kube)
			e := (&executor{kubernetesClients: provider}).WithCloudCredentials(CloudCredentials{Mode: authz.ModeEnforce})

			err := e.Delete(t.Context(), Options{
				RootDir:        t.TempDir(),
				EnvConfig:      &recipes.Configuration{},
				EnvRecipe:      &recipes.EnvironmentDefinition{Name: "test-recipe", TemplatePath: "test/module/source"},
				ResourceRecipe: resourceRecipe,
			})

			commands, readErr := os.ReadFile(commandLog)
			if readErr != nil {
				require.ErrorIs(t, readErr, os.ErrNotExist)
			}
			require.NotContains(t, string(commands), "destroy\n")
			if tc.withState {
				require.ErrorContains(t, err, "azurerm provider credentials are not available in authorization mode enforce")
				return
			}
			require.NoError(t, err)
			require.NotContains(t, string(commands), "get\n", "no module is fetched when there is no state to destroy")
		})
	}
}

func TestDeleteUsesMovedState(t *testing.T) {
	const currentSuffix = "09ed17eb3264f9613cc5cdee1a9c01e3765da963"
	const legacySuffix = "3e4dc89bbe6e3ad3b17e413b3f776184a6d3c75f"
	currentName, legacyName := backends.KubernetesBackendNamePrefix+currentSuffix, backends.KubernetesBackendNamePrefix+legacySuffix
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")

	snapshotsPath := installBackendTestTerraform(t)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	options := Options{
		RootDir:   t.TempDir(),
		EnvConfig: &recipes.Configuration{},
		EnvRecipe: &recipes.EnvironmentDefinition{Name: "test-recipe", TemplatePath: "test/module/source"},
		ResourceRecipe: &recipes.ResourceMetadata{
			Name:          "widget",
			ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/extenders/widget",
			EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/env",
		},
	}

	kube := fake.NewClientset()
	_, err := kube.CoreV1().Secrets(backends.RadiusNamespace).Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: legacyName, Namespace: backends.RadiusNamespace},
		Data:       map[string][]byte{"tfstate": []byte("existing-state")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	// The first lookup of the legacy name resolves the backend. The migration moves the state before the second one,
	// the check that the state exists before it is destroyed.
	legacyLookups := 0
	kube.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() != legacyName {
			return false, nil, nil
		}
		legacyLookups++
		if legacyLookups == 2 {
			stored, err := kube.Tracker().Get(secrets, backends.RadiusNamespace, legacyName)
			require.NoError(t, err)
			moved := stored.(*corev1.Secret).DeepCopy()
			moved.Name = currentName
			require.NoError(t, kube.Tracker().Create(secrets, moved, backends.RadiusNamespace))
			require.NoError(t, kube.Tracker().Delete(secrets, backends.RadiusNamespace, legacyName))
		}
		return false, nil, nil
	})
	provider := kubernetesclientprovider.KubernetesClientProvider{}
	provider.SetClientGoClient(kube)
	e := executor{kubernetesClients: provider}

	require.NoError(t, e.Delete(t.Context(), options))
	require.Equal(t, 2, legacyLookups)

	destroyed := false
	for _, snapshot := range readBackendSnapshots(t, snapshotsPath) {
		if snapshot.Command != "destroy" {
			continue
		}
		var cfg config.TerraformConfig
		require.NoError(t, json.Unmarshal(snapshot.Config, &cfg))
		backend, ok := cfg.Terraform.Backend[backends.BackendKubernetes].(map[string]any)
		require.True(t, ok)
		require.Equal(t, currentSuffix, backend["secret_suffix"], "the destroy must use the moved state")
		destroyed = true
	}
	require.True(t, destroyed, "the resources recorded in the moved state must be destroyed")

	remaining, err := kube.CoreV1().Secrets(backends.RadiusNamespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, remaining.Items, "the moved state is deleted after the destroy")
}

// TestDeleteRetiresCopiedLegacyState covers a delete that destroys the resources of a state that the SHA-256 migration
// copied to its current name but did not finish moving. The legacy state the copy was made from must be deleted too, or
// a resource created again with the same ID would use the state of the deleted resource.
func TestDeleteRetiresCopiedLegacyState(t *testing.T) {
	const currentSuffix = "09ed17eb3264f9613cc5cdee1a9c01e3765da963"
	const legacySuffix = "3e4dc89bbe6e3ad3b17e413b3f776184a6d3c75f"
	currentName, legacyName := backends.KubernetesBackendNamePrefix+currentSuffix, backends.KubernetesBackendNamePrefix+legacySuffix

	snapshotsPath := installBackendTestTerraform(t)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	options := Options{
		RootDir:   t.TempDir(),
		EnvConfig: &recipes.Configuration{},
		EnvRecipe: &recipes.EnvironmentDefinition{Name: "test-recipe", TemplatePath: "test/module/source"},
		ResourceRecipe: &recipes.ResourceMetadata{
			Name:          "widget",
			ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/extenders/widget",
			EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/env",
		},
	}

	stateLabels := func(suffix string) map[string]string {
		return map[string]string{"tfstate": "true", "tfstateSecretSuffix": suffix, "tfstateWorkspace": "default"}
	}
	kube := fake.NewClientset()
	legacy, err := kube.CoreV1().Secrets(backends.RadiusNamespace).Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: legacyName, Namespace: backends.RadiusNamespace, UID: "uid-legacy", Labels: stateLabels(legacySuffix)},
		Data:       map[string][]byte{"tfstate": []byte("existing-state")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	// The migration published a copy that records the version of the legacy state it was copied from.
	parts := fmt.Sprintf(`[{"uid":%q,"resourceVersion":%q}]`, legacy.UID, legacy.ResourceVersion)
	_, err = kube.CoreV1().Secrets(backends.RadiusNamespace).Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: currentName, Namespace: backends.RadiusNamespace, Labels: stateLabels(currentSuffix),
			Annotations: map[string]string{backends.AnnotationStateMigratedParts: parts},
		},
		Data: map[string][]byte{"tfstate": []byte("existing-state")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	provider := kubernetesclientprovider.KubernetesClientProvider{}
	provider.SetClientGoClient(kube)
	e := executor{kubernetesClients: provider}
	require.NoError(t, e.Delete(t.Context(), options))

	destroyed := false
	for _, snapshot := range readBackendSnapshots(t, snapshotsPath) {
		if snapshot.Command != "destroy" {
			continue
		}
		var cfg config.TerraformConfig
		require.NoError(t, json.Unmarshal(snapshot.Config, &cfg))
		backend, ok := cfg.Terraform.Backend[backends.BackendKubernetes].(map[string]any)
		require.True(t, ok)
		require.Equal(t, currentSuffix, backend["secret_suffix"], "the destroy must use the published copy")
		destroyed = true
	}
	require.True(t, destroyed)

	remaining, err := kube.CoreV1().Secrets(backends.RadiusNamespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, remaining.Items, "the legacy state the copy was made from must be deleted with the copy")
}

func TestGenerateConfigRejectsInvalidOutputMappingBeforeProviderSetup(t *testing.T) {
	workingDir := t.TempDir()
	tf, err := tfexec.NewTerraform(workingDir, os.Args[0])
	require.NoError(t, err)
	require.NoError(t, tf.SetEnv(map[string]string{terraformGetTestHelper: "1"}))

	options := Options{
		EnvRecipe: &recipes.EnvironmentDefinition{
			Name:         "test-recipe",
			TemplatePath: "test/module/source",
			ResourceType: "Test.Resources/widgets",
			Outputs:      map[string]string{"host": "missing"},
		},
		ResourceRecipe: &recipes.ResourceMetadata{},
	}

	e := executor{}
	_, err = e.generateConfig(t.Context(), tf, options, backends.CloudBackendAuth{}, requireValidOutputMappings, strictParameterResolution)
	require.EqualError(t, err, `recipe "test-recipe" for resource type "Test.Resources/widgets": invalid outputs mapping: no declared module output matches outputs["host"] -> "missing"; available module outputs: "endpoint"`)
}

func TestGenerateConfigDirectModuleParameterResolution(t *testing.T) {
	tests := []struct {
		name           string
		validationMode outputMappingValidationMode
		paramMode      parameterResolutionMode
		expectedErr    string
		expectedParams map[string]any
	}{
		{
			name:           "deploy fails on unresolved expression",
			validationMode: requireValidOutputMappings,
			paramMode:      strictParameterResolution,
			expectedErr:    `parameter "missing": unresolved expression {{context.resource.properties.missing}}: expression evaluated to null`,
		},
		{
			name:           "delete passes unresolved expression through",
			validationMode: skipOutputMappingValidation,
			paramMode:      bestEffortParameterResolution,
			expectedParams: map[string]any{
				"name":    "widget",
				"missing": "{{context.resource.properties.missing}}",
				"size":    "large",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workingDir := t.TempDir()
			tf, err := tfexec.NewTerraform(workingDir, os.Args[0])
			require.NoError(t, err)
			require.NoError(t, tf.SetEnv(map[string]string{terraformGetTestHelper: "1"}))

			kubernetesClients := kubernetesclientprovider.KubernetesClientProvider{}
			kubernetesClients.SetClientGoClient(fake.NewSimpleClientset())

			options := Options{
				EnvConfig: &recipes.Configuration{},
				EnvRecipe: &recipes.EnvironmentDefinition{
					Name:         "test-recipe",
					TemplatePath: "test/module/source",
					ResourceType: "Test.Resources/widgets",
					Parameters: map[string]any{
						"name": "{{context.resource.name}}",
						"size": "{{context.resource.properties.tier == \"premium\" ? \"large\" : \"small\"}}",
					},
				},
				ResourceRecipe: &recipes.ResourceMetadata{
					Name:          "widget",
					ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/widgets/widget",
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/test-env",
					Properties:    map[string]any{"tier": "premium"},
					Parameters: map[string]any{
						"missing": "{{context.resource.properties.missing}}",
					},
				},
			}

			e := executor{kubernetesClients: kubernetesClients}
			_, err = e.generateConfig(t.Context(), tf, options, backends.CloudBackendAuth{}, tc.validationMode, tc.paramMode)
			if tc.expectedErr != "" {
				require.ErrorContains(t, err, tc.expectedErr)
				_, ok := errors.AsType[*paramresolver.ResolutionError](err)
				require.True(t, ok, "expected a *paramresolver.ResolutionError, got %T", err)
				return
			}
			require.NoError(t, err)

			content, err := os.ReadFile(filepath.Join(workingDir, "main.tf.json"))
			require.NoError(t, err)
			var generated struct {
				Module map[string]map[string]any `json:"module"`
			}
			require.NoError(t, json.Unmarshal(content, &generated))
			module := generated.Module["test-recipe"]
			for key, expected := range tc.expectedParams {
				require.Equal(t, expected, module[key], "parameter %q", key)
			}
		})
	}
}

func TestValidateOutputMappings(t *testing.T) {
	definition := &recipes.EnvironmentDefinition{
		Name:          "service-bus",
		ResourceType:  "Applications.Messaging/rabbitMQQueues",
		Outputs:       map[string]string{"host": "endpoint"},
		SecretOutputs: map[string]string{"connectionString": "primaryConnectionString"},
	}
	module := &moduleInspectResult{
		OutputSensitivity: map[string]bool{
			"endpoint": false,
		},
	}

	err := validateOutputMappings(definition, module, requireValidOutputMappings)
	require.EqualError(t, err, `recipe "service-bus" for resource type "Applications.Messaging/rabbitMQQueues": invalid outputs mapping: no declared module output matches secrets["connectionString"] -> "primaryConnectionString"; available module outputs: "endpoint"`)

	err = validateOutputMappings(definition, module, skipOutputMappingValidation)
	require.NoError(t, err)
}

func TestUsesOutputMappings(t *testing.T) {
	definition := &recipes.EnvironmentDefinition{
		Outputs: map[string]string{"host": "endpoint"},
	}

	tests := []struct {
		name           string
		hasResult      bool
		validationMode outputMappingValidationMode
		expected       bool
	}{
		{
			name:           "deploy uses mappings instead of result",
			hasResult:      true,
			validationMode: requireValidOutputMappings,
			expected:       true,
		},
		{
			name:           "delete preserves result behavior",
			hasResult:      true,
			validationMode: skipOutputMappingValidation,
			expected:       false,
		},
		{
			name:           "direct module deletion keeps mapped outputs",
			validationMode: skipOutputMappingValidation,
			expected:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			module := &moduleInspectResult{ResultOutputExists: tt.hasResult}
			require.Equal(t, tt.expected, usesOutputMappings(definition, module, tt.validationMode))
		})
	}
}

func Test_GetTerraformConfig(t *testing.T) {
	// Create a temporary directory for testing.
	testDir := t.TempDir()

	options := Options{
		EnvRecipe: &recipes.EnvironmentDefinition{
			Name:         "test-recipe",
			TemplatePath: "test/module/source",
		},
		ResourceRecipe: &recipes.ResourceMetadata{},
	}

	expectedConfig := config.TerraformConfig{
		Module: map[string]config.TFModuleConfig{
			"test-recipe": {"source": "test/module/source"}},
	}
	tfConfig, err := getTerraformConfig(t.Context(), testDir, options)
	require.NoError(t, err)
	require.Equal(t, &expectedConfig, tfConfig)
}

func Test_GetTerraformConfig_NoProviderAliasPlaceholders(t *testing.T) {
	testDir := t.TempDir()

	options := Options{
		EnvConfig: &recipes.Configuration{
			RecipeConfig: dm.RecipeConfigProperties{
				Terraform: dm.TerraformConfigProperties{
					Providers: map[string][]dm.ProviderConfigProperties{
						"azurerm": {
							{AdditionalProperties: map[string]any{"subscription_id": "sub"}},
							{AdditionalProperties: map[string]any{"alias": "custom", "subscription_id": "sub"}},
						},
					},
				},
			},
		},
		EnvRecipe: &recipes.EnvironmentDefinition{
			Name:         "test-recipe",
			TemplatePath: "test/module/source",
		},
		ResourceRecipe: &recipes.ResourceMetadata{},
	}

	// Placeholders are added only to retry a failed module download, so the first download
	// uses the module configuration only.
	expectedConfig := config.TerraformConfig{
		Module: map[string]config.TFModuleConfig{
			"test-recipe": {"source": "test/module/source"},
		},
	}
	tfConfig, err := getTerraformConfig(t.Context(), testDir, options)
	require.NoError(t, err)
	require.Equal(t, &expectedConfig, tfConfig)

	content, err := os.ReadFile(filepath.Join(testDir, "main.tf.json"))
	require.NoError(t, err)
	require.JSONEq(t, `{
		"terraform": null,
		"module": {"test-recipe": {"source": "test/module/source"}}
	}`, string(content))
}

func Test_GetTerraformConfig_EmptyRecipeName(t *testing.T) {
	// Create a temporary directory for testing.
	testDir := t.TempDir()

	options := Options{
		EnvRecipe: &recipes.EnvironmentDefinition{
			Name:         "",
			TemplatePath: "test/module/source",
		},
		ResourceRecipe: &recipes.ResourceMetadata{},
	}

	_, err := getTerraformConfig(t.Context(), testDir, options)
	require.Error(t, err)
	require.Equal(t, err, ErrRecipeNameEmpty)
}

func Test_GetTerraformConfig_InvalidDirectory(t *testing.T) {
	workingDir := "invalid-directory"
	options := Options{
		EnvRecipe: &recipes.EnvironmentDefinition{
			Name:         "test-recipe",
			TemplatePath: "test/module/source",
		},
		ResourceRecipe: &recipes.ResourceMetadata{},
	}

	_, err := getTerraformConfig(t.Context(), workingDir, options)
	require.Error(t, err)
	require.Contains(t, err.Error(), "error creating file: open invalid-directory/main.tf.json: no such file or directory")
}

func TestSetEnvironmentVariables(t *testing.T) {
	testCase := []struct {
		name    string
		opts    Options
		wantErr bool
	}{
		{
			name: "set environment variables",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{
						Env: dm.EnvironmentVariables{
							AdditionalProperties: map[string]string{
								"TEST_ENV_VAR1": "value1",
								"TEST_ENV_VAR2": "value2",
							},
						},
					},
				},
			},
		},
		{
			name: "set environment variables with secrets",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{
						Env: dm.EnvironmentVariables{
							AdditionalProperties: map[string]string{
								"TEST_ENV_VAR1": "value1",
								"TEST_ENV_VAR2": "value2",
							},
						},
						EnvSecrets: map[string]dm.SecretReference{
							"TEST_ENV_VAR3": {
								Source: "secretstoreid1",
								Key:    "secretkey1",
							},
						},
					},
				},
				Secrets: map[string]recipes.SecretData{
					"secretstoreid1": {
						Type: "generic",
						Data: map[string]string{"secretkey1": "secretvalue1"},
					},
				},
			},
		},
		{
			name: "missing secret keys",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{
						Env: dm.EnvironmentVariables{
							AdditionalProperties: map[string]string{
								"TEST_ENV_VAR1": "value1",
								"TEST_ENV_VAR2": "value2",
							},
						},
						EnvSecrets: map[string]dm.SecretReference{
							"TEST_ENV_VAR3": {
								Source: "secretstoreid1",
								Key:    "secretkey1",
							},
						},
					},
				},
				Secrets: map[string]recipes.SecretData{
					"secretstoreid2": {
						Type: "generic",
						Data: map[string]string{"secretkey2": "secretvalue2"},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "missing secret data",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{
						EnvSecrets: map[string]dm.SecretReference{
							"TEST_ENV_VAR3": {
								Source: "secretstoreid1",
								Key:    "secretkey1",
							},
						},
					},
				},
				Secrets: map[string]recipes.SecretData{
					"secretstoreid2": {
						Type: "generic",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "AdditionalProperties set to nil",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{
						Env: dm.EnvironmentVariables{
							AdditionalProperties: nil,
						},
					},
				},
			},
		},
		{
			name: "no environment variables",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{},
				},
			},
		},
		{
			name: "provider_installation writes .terraformrc and sets TF_CLI_CONFIG_FILE",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{
						Terraform: dm.TerraformConfigProperties{
							ProviderInstallation: &dm.TerraformProviderInstallation{
								NetworkMirror: &dm.TerraformProviderMirror{
									URL:     "https://mirror.example.com/",
									Include: []string{"*"},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tc := range testCase {
		t.Run(tc.name, func(t *testing.T) {
			workingDir := t.TempDir()

			tf, err := tfexec.NewTerraform(workingDir, filepath.Join(workingDir, "terraform"))
			require.NoError(t, err)

			e := executor{}
			_, err = e.prepareExecution(t.Context(), tf, tc.opts)

			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			// When provider_installation is set, the helper should have written .terraformrc
			// into the working directory.
			if tc.opts.EnvConfig != nil && tc.opts.EnvConfig.RecipeConfig.Terraform.ProviderInstallation != nil {
				_, statErr := os.Stat(filepath.Join(workingDir, terraformCLIConfigFileName))
				require.NoError(t, statErr, "expected .terraformrc to be written to working dir")
			}
		})
	}
}

func TestPrepareExecutionCLIConfig(t *testing.T) {
	tests := []struct {
		name      string
		opts      Options
		wantFile  bool
		wantError bool
	}{
		{
			name:     "nil EnvConfig is a no-op",
			opts:     Options{},
			wantFile: false,
		},
		{
			name: "nil ProviderInstallation is a no-op",
			opts: Options{
				EnvConfig: &recipes.Configuration{},
			},
			wantFile: false,
		},
		{
			name: "writes .terraformrc when ProviderInstallation is set",
			opts: Options{
				EnvConfig: &recipes.Configuration{
					RecipeConfig: dm.RecipeConfigProperties{
						Terraform: dm.TerraformConfigProperties{
							ProviderInstallation: &dm.TerraformProviderInstallation{
								NetworkMirror: &dm.TerraformProviderMirror{
									URL: "https://mirror.example.com/",
								},
							},
						},
					},
				},
			},
			wantFile: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workingDir := t.TempDir()
			tf, err := tfexec.NewTerraform(workingDir, filepath.Join(workingDir, "terraform"))
			require.NoError(t, err)

			e := executor{}
			_, err = e.prepareExecution(t.Context(), tf, tc.opts)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			path := filepath.Join(workingDir, terraformCLIConfigFileName)
			_, statErr := os.Stat(path)
			if tc.wantFile {
				require.NoError(t, statErr)
			} else {
				require.True(t, os.IsNotExist(statErr))
			}
		})
	}
}

func TestSplitEnvVar(t *testing.T) {
	tests := []struct {
		name    string
		envVars []string
		want    map[string]string
	}{
		{
			name:    "nil input",
			envVars: nil,
			want:    map[string]string{},
		},
		{
			name:    "empty input",
			envVars: []string{},
			want:    map[string]string{},
		},
		{
			name:    "single variable",
			envVars: []string{"VAR1=value1"},
			want:    map[string]string{"VAR1": "value1"},
		},
		{
			name:    "multiple variables",
			envVars: []string{"VAR1=value1", "VAR2=value2"},
			want:    map[string]string{"VAR1": "value1", "VAR2": "value2"},
		},
		{
			name:    "variable with no value",
			envVars: []string{"VAR1="},
			want:    map[string]string{"VAR1": ""},
		},
		{
			name:    "variable with equals sign in value",
			envVars: []string{"VAR1=value1=value2"},
			want:    map[string]string{"VAR1": "value1=value2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitEnvVar(tt.envVars); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("splitEnvVar() = %v, want %v", got, tt.want)
			}
		})
	}
}
