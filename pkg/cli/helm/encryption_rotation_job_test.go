//go:build !windows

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
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/radius-project/radius/pkg/crypto/encryption"
	"github.com/stretchr/testify/require"
	helm "helm.sh/helm/v4/pkg/action"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/kubernetes"
	controller_runtime "sigs.k8s.io/controller-runtime/pkg/client"
	runtimelog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// TestEncryptionKeyRotationJob runs the shipping key rotation CronJob script with a real kubectl against an isolated
// API server, then checks that Radius can still decrypt data encrypted before the rotation.
func TestEncryptionKeyRotationJob(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	for _, tool := range []string{"bash", "jq", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("The rotation script needs %s.", tool)
		}
	}
	// The script runs in a Debian-based image; BSD date and base64 don't accept its flags.
	if exec.Command("date", "-u", "-d", "+1 days").Run() != nil || exec.Command("base64", "-w", "0", "/dev/null").Run() != nil {
		t.Skip("The rotation script needs GNU date and base64, as in its container image.")
	}
	kubectl := filepath.Join(os.Getenv("KUBEBUILDER_ASSETS"), "kubectl")
	require.FileExists(t, kubectl)
	runtimelog.SetLogger(logr.Discard())

	kubeconfig, client := startTestAPIServer(t)
	restConfig := newTestRESTConfig(t, kubeconfig)
	runtimeClient, err := controller_runtime.New(restConfig, controller_runtime.Options{})
	require.NoError(t, err)
	_, chart := shippingTemplatesChart(t, "_helpers.tpl", "dynamic-rp/secret.yaml", "encryption-rotation-cronjob.yaml")
	values := shippingEncryptionValues(t)
	rotation := values["encryption"].(map[string]any)["rotation"].(map[string]any)
	intervalDays, ok := rotation["intervalDays"].(float64)
	require.True(t, ok)

	t.Run("rotates and keeps earlier keys", func(t *testing.T) {
		namespace := "rotation-job"
		script := installKeyRotationJob(t, kubeconfig, client, chart, values, namespace)
		secrets := client.CoreV1().Secrets(namespace)
		provider := encryption.NewKubernetesKeyProvider(runtimeClient, &encryption.KubernetesKeyProviderOptions{Namespace: namespace})
		paths := []string{"password"}
		resourceID := "/planes/radius/local/resourceGroups/test/providers/Test.Resources/secrets/test"
		handler, err := encryption.NewSensitiveDataHandlerFromProvider(t.Context(), provider)
		require.NoError(t, err)
		encrypted := map[string]any{"password": "before rotation"}
		require.NoError(t, handler.EncryptSensitiveFields(encrypted, paths, resourceID))
		original := readKeyStore(t, client, namespace)

		for version := 2; version <= 3; version++ {
			output := runKeyRotationScript(t, script, kubeconfig, kubectl)
			require.Contains(t, output, "Key rotation completed successfully")

			secret, err := secrets.Get(t.Context(), encryption.DefaultEncryptionKeySecretName, metav1.GetOptions{})
			require.NoError(t, err)
			store := readKeyStore(t, client, namespace)
			require.Equal(t, version, store.CurrentVersion)
			require.Len(t, store.Keys, version, "Rotation must keep keys that have not expired.")
			require.Equal(t, original.Keys["1"], store.Keys["1"])
			current := store.Keys[strconv.Itoa(version)]
			require.Equal(t, version, current.Version)
			require.Equal(t, current.CreatedAt, secret.Annotations["radius.dev/last-rotation"])
			createdAt, err := time.Parse(time.RFC3339, current.CreatedAt)
			require.NoError(t, err)
			expiresAt, err := time.Parse(time.RFC3339, current.ExpiresAt)
			require.NoError(t, err)
			// The script reads the clock separately for each timestamp, so they can straddle a second.
			interval := time.Duration(intervalDays) * 24 * time.Hour
			require.GreaterOrEqual(t, expiresAt.Sub(createdAt), interval)
			require.LessOrEqual(t, expiresAt.Sub(createdAt), interval+5*time.Second)
			for _, key := range store.Keys {
				require.NotContains(t, output, key.Key, "The job must not log key material.")
			}

			key, currentVersion, err := provider.GetCurrentKey(t.Context())
			require.NoError(t, err)
			require.Equal(t, version, currentVersion)
			for _, other := range store.Keys {
				if other.Version != version {
					require.NotEqual(t, other.Key, base64.StdEncoding.EncodeToString(key))
				}
			}

			decrypted := map[string]any{"password": encrypted["password"]}
			rotatedHandler, err := encryption.NewSensitiveDataHandlerFromProvider(t.Context(), provider)
			require.NoError(t, err)
			require.NoError(t, rotatedHandler.DecryptSensitiveFields(t.Context(), decrypted, paths, resourceID))
			require.Equal(t, "before rotation", decrypted["password"])
		}
	})

	t.Run("removes keys past the grace period", func(t *testing.T) {
		namespace := "rotation-job-prune"
		script := installKeyRotationJob(t, kubeconfig, client, chart, values, namespace)
		// Every key is past the grace period, so only the rule that keeps the previous key saves key 3.
		expiresAt := time.Now().UTC().AddDate(-1, 0, 0)
		store := encryption.KeyStore{CurrentVersion: 3, Keys: map[string]encryption.KeyData{}}
		for version := 1; version <= 3; version++ {
			key, err := encryption.GenerateKey()
			require.NoError(t, err)
			store.Keys[strconv.Itoa(version)] = encryption.KeyData{
				Key:       base64.StdEncoding.EncodeToString(key),
				Version:   version,
				CreatedAt: expiresAt.AddDate(0, 0, -90).Format(time.RFC3339),
				ExpiresAt: expiresAt.Format(time.RFC3339),
			}
		}
		data, err := json.Marshal(store)
		require.NoError(t, err)
		patch, err := json.Marshal(corev1.Secret{Data: map[string][]byte{encryption.DefaultEncryptionKeySecretKey: data}})
		require.NoError(t, err)
		_, err = client.CoreV1().Secrets(namespace).Patch(t.Context(), encryption.DefaultEncryptionKeySecretName,
			types.MergePatchType, patch, metav1.PatchOptions{})
		require.NoError(t, err)

		runKeyRotationScript(t, script, kubeconfig, kubectl)

		rotated := readKeyStore(t, client, namespace)
		require.Equal(t, 4, rotated.CurrentVersion)
		require.ElementsMatch(t, []string{"3", "4"}, keysOf(rotated.Keys),
			"Rotation must remove keys past the grace period and keep the current and previous keys.")
		require.Equal(t, store.Keys["3"], rotated.Keys["3"])
	})
}

// shippingEncryptionValues returns the encryption and global values from the shipping
// values.yaml. The rotation templates read global.rbac to pick the job's identity.
func shippingEncryptionValues(t *testing.T) map[string]any {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "Chart", "values.yaml"))
	require.NoError(t, err)
	var values map[string]any
	require.NoError(t, yaml.Unmarshal(content, &values))
	require.Contains(t, values, "encryption")
	require.Contains(t, values, "global")
	return map[string]any{"encryption": values["encryption"], "global": values["global"]}
}

// installKeyRotationJob installs the chart in namespace and returns the rotation CronJob's script.
func installKeyRotationJob(t *testing.T, kubeconfig string, client kubernetes.Interface, chart *chart.Chart, values map[string]any, namespace string) string {
	t.Helper()
	flags := genericclioptions.NewConfigFlags(false)
	flags.KubeConfig = &kubeconfig
	flags.Namespace = &namespace
	configuration := &helm.Configuration{}
	require.NoError(t, configuration.Init(flags, namespace, helmDriverSecret))
	_, err := NewHelmClient().RunHelmInstall(configuration, chart, values, "radius", namespace, false, time.Minute, nil)
	require.NoError(t, err)

	cronJob, err := client.BatchV1().CronJobs(namespace).Get(t.Context(), "radius-key-rotation", metav1.GetOptions{})
	require.NoError(t, err)
	containers := cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers
	require.Len(t, containers, 1)
	require.Len(t, containers[0].Command, 3)
	require.Equal(t, []string{"/bin/bash", "-c"}, containers[0].Command[:2])
	return containers[0].Command[2]
}

// runKeyRotationScript runs script with the envtest kubectl and returns its combined output.
func runKeyRotationScript(t *testing.T, script, kubeconfig, kubectl string) string {
	t.Helper()
	command := exec.CommandContext(t.Context(), "bash", "-c", script)
	command.Env = []string{
		"PATH=" + filepath.Dir(kubectl) + string(os.PathListSeparator) + os.Getenv("PATH"),
		"KUBECONFIG=" + kubeconfig,
		"HOME=" + t.TempDir(),
	}
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	return string(output)
}

func readKeyStore(t *testing.T, client kubernetes.Interface, namespace string) encryption.KeyStore {
	t.Helper()
	secret, err := client.CoreV1().Secrets(namespace).Get(t.Context(), encryption.DefaultEncryptionKeySecretName, metav1.GetOptions{})
	require.NoError(t, err)
	var store encryption.KeyStore
	require.NoError(t, json.Unmarshal(secret.Data[encryption.DefaultEncryptionKeySecretKey], &store))
	return store
}

func keysOf(keys map[string]encryption.KeyData) []string {
	names := make([]string, 0, len(keys))
	for name := range keys {
		names = append(names, name)
	}
	return names
}
