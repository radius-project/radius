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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/controller/reconciler"
	radiuskubernetes "github.com/radius-project/radius/pkg/kubernetes"
	"github.com/radius-project/radius/test/k8sutil"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
)

func TestEnsureNamespace(t *testing.T) {
	f := k8sfake.NewClientset(&v1.Namespace{Name: "radius-test"})

	k8sutil.PrependPatchReactor(f, "namespaces", func(pa clienttesting.PatchAction) runtime.Object {
		return &v1.Namespace{
			Name: pa.GetName(),
		}
	})

	ctx := t.Context()
	err := EnsureNamespace(ctx, f, "radius-test")
	require.NoError(t, err)
	_, err = f.CoreV1().Namespaces().Get(ctx, "radius-test", meta_v1.GetOptions{})
	require.NoError(t, err)
}

// PerformRadiusCleanup runs after Helm removed Radius, so a canceled caller must stop it from deleting more data and
// must not see success.
func TestPerformRadiusCleanup_StopsWhenCanceled(t *testing.T) {
	plan := CleanupPlan{
		APIServices: []string{"v1alpha3.api.ucp.dev"},
		CRDs:        []string{"recipes.radapp.io"},
		Namespaces:  []string{"radius-system"},
	}
	for _, tt := range []struct {
		name          string
		cancelFirst   bool
		wantDeletions int
	}{
		{name: "canceled before the cleanup", cancelFirst: true, wantDeletions: 0},
		{name: "canceled during the first deletion", wantDeletions: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var mu sync.Mutex
			var deletions []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					mu.Lock()
					deletions = append(deletions, r.URL.Path)
					mu.Unlock()
					cancel()
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
			}))
			defer server.Close()
			k8sutil.WriteKubeconfig(t, k8sutil.IsolateKubeconfig(t), "test-context", map[string]string{"test-context": server.URL})
			if tt.cancelFirst {
				cancel()
			}

			err := (&Impl{}).PerformRadiusCleanup(ctx, "test-context", plan)

			require.ErrorIs(t, err, context.Canceled)
			mu.Lock()
			defer mu.Unlock()
			require.Len(t, deletions, tt.wantDeletions)
		})
	}
}

func TestDeleteNamespace(t *testing.T) {
	namespace := "radius-test"
	f := k8sfake.NewClientset(&v1.Namespace{Name: namespace})

	ctx := t.Context()
	_, err := f.CoreV1().Namespaces().Get(ctx, namespace, meta_v1.GetOptions{})
	require.NoError(t, err)
	err = deleteNamespace(ctx, f, namespace)
	require.NoError(t, err)
	_, err = f.CoreV1().Namespaces().Get(ctx, namespace, meta_v1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "expected not found error but got %v", err)
}

// A namespace that replaced the one the user confirmed for purge must survive the purge.
func TestDeleteNamespaceUID(t *testing.T) {
	namespace := "radius-test"
	ctx := t.Context()

	replaced := k8sfake.NewClientset(&v1.Namespace{Name: namespace, UID: "replacement"})
	// The fake tracker ignores delete preconditions, so enforce the UID precondition as the API server does.
	replaced.PrependReactor("delete", "namespaces", func(action clienttesting.Action) (bool, runtime.Object, error) {
		preconditions := action.(clienttesting.DeleteAction).GetDeleteOptions().Preconditions
		if preconditions == nil || preconditions.UID == nil || *preconditions.UID == "replacement" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewConflict(v1.Resource("namespaces"), namespace, errors.New("UID precondition failed"))
	})
	uids, err := namespaceUIDs(ctx, replaced, []string{namespace, "missing"})
	require.NoError(t, err)
	require.Equal(t, map[string]types.UID{namespace: "replacement"}, uids)
	err = deleteNamespaceUID(ctx, replaced, namespace, "confirmed")
	require.ErrorContains(t, err, "was replaced after it was confirmed")
	// PerformRadiusCleanup joins the refusal with other cleanup errors; the command must still find it.
	require.Equal(t, []string{namespace}, ReplacedNamespaces(fmt.Errorf("purge: %w", errors.Join(errors.New("other"), err))))
	_, err = replaced.CoreV1().Namespaces().Get(ctx, namespace, meta_v1.GetOptions{})
	require.NoError(t, err, "rad must keep the replacement namespace")

	confirmed := k8sfake.NewClientset(&v1.Namespace{Name: namespace, UID: "confirmed"})
	require.NoError(t, deleteNamespaceUID(ctx, confirmed, namespace, "confirmed"))
	_, err = confirmed.CoreV1().Namespaces().Get(ctx, namespace, meta_v1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "expected not found error but got %v", err)
}

func TestGetContextFromConfigFileIfExists(t *testing.T) {
	configFile, err := os.CreateTemp("", "")
	require.NoError(t, err)
	defer os.Remove(configFile.Name())

	err = os.WriteFile(configFile.Name(), []byte(`
kind: Config
apiVersion: v1
clusters:
- cluster:
    api-version: v1
    server: https://kubernetes.default.svc:443
  name: kubeconfig-cluster
contexts:
- context:
    cluster: kubeconfig-cluster
    namespace: default
    user: kubeconfig-user
  name: kubeconfig-context
- context:
    cluster: kubeconfig-test
    namespace: default
    user: kubeconfig-user
  name: kubeconfig-test
current-context: kubeconfig-context
users:
- name: kubeconfig-user
`), os.FileMode(0755))
	require.NoError(t, err)

	emptyConfig, err := os.CreateTemp("", "")
	require.NoError(t, err)
	defer os.Remove(emptyConfig.Name())

	err = os.WriteFile(emptyConfig.Name(), []byte(`
kind: Config
apiVersion: v1
clusters:
- cluster:
    api-version: v1
    server: https://kubernetes.default.svc:443
  name: kubeconfig-cluster
contexts:
users:
- name: kubeconfig-user
`), os.FileMode(0755))
	require.NoError(t, err)

	tests := []struct {
		name       string
		configFile string
		in         string
		out        string
		err        error
	}{
		{
			name:       "get kubeconfig-context",
			configFile: configFile.Name(),
			in:         "kubeconfig-context",
			out:        "kubeconfig-context",
			err:        nil,
		},
		{
			name:       "get default context",
			configFile: configFile.Name(),
			in:         "",
			out:        "kubeconfig-context",
			err:        nil,
		},
		{
			name:       "get kubeconfig-test",
			configFile: configFile.Name(),
			in:         "kubeconfig-test",
			out:        "kubeconfig-test",
			err:        nil,
		},
		{
			name:       "try to get non-existing context",
			configFile: configFile.Name(),
			in:         "unknown",
			err:        errors.New("kubernetes context 'unknown' could not be found"),
		},
		{
			name:       "no specified context",
			configFile: emptyConfig.Name(),
			in:         "",
			err:        errors.New("no kubernetes context is set"),
		},
		{
			name:       "try to get non-existing config file",
			configFile: "non-existing",
			in:         "",
			err:        errors.New("open non-existing: no such file or directory"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			contextName, err := GetContextFromConfigFileIfExists(tc.configFile, tc.in)
			if tc.err != nil {
				require.ErrorContains(t, err, tc.err.Error())
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.out, contextName)
			}
		})
	}
}

// Test_GetKubeContext_UsesKUBECONFIG verifies that GetKubeContext reads the kubeconfig that KUBECONFIG selects
// instead of ~/.kube/config, as Helm does.
func Test_GetKubeContext_UsesKUBECONFIG(t *testing.T) {
	useEnvKubeconfig(t)

	config, err := (&Impl{}).GetKubeContext()
	require.NoError(t, err)
	require.Equal(t, "env-context", config.CurrentContext)
	require.NotContains(t, config.Contexts, "home-context")
}

// Test_GetContextFromConfigFileIfExists_UsesKUBECONFIG verifies that GetContextFromConfigFileIfExists reads the
// kubeconfig that KUBECONFIG selects when no path is given.
func Test_GetContextFromConfigFileIfExists_UsesKUBECONFIG(t *testing.T) {
	explicitPath := useEnvKubeconfig(t)

	t.Run("default kubeconfig", func(t *testing.T) {
		contextName, err := GetContextFromConfigFileIfExists("", "")
		require.NoError(t, err)
		require.Equal(t, "env-context", contextName)

		_, err = GetContextFromConfigFileIfExists("", "home-context")
		require.ErrorContains(t, err, "kubernetes context 'home-context' could not be found")
	})

	t.Run("explicit path ignores KUBECONFIG", func(t *testing.T) {
		contextName, err := GetContextFromConfigFileIfExists(explicitPath, "")
		require.NoError(t, err)
		require.Equal(t, "explicit-context", contextName)
	})
}

// useEnvKubeconfig writes a home kubeconfig with home-context and points KUBECONFIG at a file with env-context. It
// returns the path of a third kubeconfig, with explicit-context, that KUBECONFIG does not list.
func useEnvKubeconfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	k8sutil.WriteKubeconfig(t, k8sutil.IsolateKubeconfig(t), "home-context", map[string]string{
		"home-context": "https://home.example.com",
	})
	envPath := filepath.Join(dir, "env.yaml")
	k8sutil.WriteKubeconfig(t, envPath, "env-context", map[string]string{"env-context": "https://env.example.com"})
	explicitPath := filepath.Join(dir, "explicit.yaml")
	k8sutil.WriteKubeconfig(t, explicitPath, "explicit-context", map[string]string{
		"explicit-context": "https://explicit.example.com",
	})
	t.Setenv(clientcmd.RecommendedConfigPathEnvVar, envPath)
	return explicitPath
}

// Deleting a CRD only starts the removal of its custom resources, such as the Radius data that resources.ucp.dev
// stores. A purge that returned before the CRD is gone would let a reinstall create the same CRD and serve that data
// again, so deleteCRDsWith waits until each CRD is gone.
func TestDeleteCRDsWaitsForRemoval(t *testing.T) {
	setCRDDeletionPoll(t, time.Millisecond, time.Second)
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: meta_v1.ObjectMeta{Name: "resources.ucp.dev"}}
	client := apiextensionsfake.NewClientset(crd)
	// The API server keeps a CRD with its cleanup finalizer until it deletes the custom resources.
	client.PrependReactor("delete", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	gets := 0
	client.PrependReactor("get", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		gets++
		if gets < 3 {
			return true, crd, nil
		}
		return true, nil, apierrors.NewNotFound(apiextensionsv1.Resource("customresourcedefinitions"), crd.Name)
	})
	require.NoError(t, deleteCRDsWith(t.Context(), client.ApiextensionsV1().CustomResourceDefinitions(), newRadiusDynamicClient(), []string{crd.Name, "missing.ucp.dev"}))
	require.GreaterOrEqual(t, gets, 3, "the purge must wait until the CRD is gone")

	stuck := apiextensionsfake.NewClientset(crd)
	stuck.PrependReactor("delete", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	setCRDDeletionPoll(t, time.Millisecond, 20*time.Millisecond)
	err := deleteCRDsWith(t.Context(), stuck.ApiextensionsV1().CustomResourceDefinitions(), newRadiusDynamicClient(), []string{crd.Name})
	require.ErrorContains(t, err, "CustomResourceDefinition resources.ucp.dev was not removed")
}

// The Radius controller finalizes DeploymentTemplates and DeploymentResources, but a purge deletes their CRDs after
// Helm removed the controller, so the purge releases the controller's finalizers from the custom resources that the
// CRD deletion is deleting. It keeps other finalizers and never touches a custom resource that is not being deleted.
func TestDeleteCRDsReleasesControllerFinalizers(t *testing.T) {
	setCRDDeletionPoll(t, time.Millisecond, 5*time.Second)
	deleting := meta_v1.Now()
	object := func(resource, kind, name string, deletion *meta_v1.Time, finalizers ...string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("radapp.io/v1alpha3")
		u.SetKind(kind)
		u.SetNamespace("app")
		u.SetName(name)
		u.SetFinalizers(finalizers)
		if deletion != nil {
			u.SetDeletionTimestamp(deletion)
		}
		return u
	}
	dyn := newRadiusDynamicClient(
		object("deploymenttemplates", "DeploymentTemplate", "deleting", &deleting, reconciler.DeploymentTemplateFinalizer, "example.com/keep"),
		object("deploymenttemplates", "DeploymentTemplate", "live", nil, reconciler.DeploymentTemplateFinalizer),
		object("deploymentresources", "DeploymentResource", "child", &deleting, reconciler.DeploymentResourceFinalizer),
	)
	names := []string{"deploymenttemplates.radapp.io", "deploymentresources.radapp.io"}
	crds := apiextensionsfake.NewClientset()
	crds.PrependReactor("delete", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	// Like the API server, keep each CRD until its deleting custom resources have no finalizers.
	crds.PrependReactor("get", "customresourcedefinitions", func(action clienttesting.Action) (bool, runtime.Object, error) {
		name := action.(clienttesting.GetAction).GetName()
		entry := controllerFinalizers[name]
		list, err := dyn.Resource(entry.resource).Namespace("").List(t.Context(), meta_v1.ListOptions{})
		require.NoError(t, err)
		for _, item := range list.Items {
			if item.GetDeletionTimestamp() != nil && slices.Contains(item.GetFinalizers(), entry.finalizer) {
				return true, &apiextensionsv1.CustomResourceDefinition{ObjectMeta: meta_v1.ObjectMeta{Name: name}}, nil
			}
		}
		return true, nil, apierrors.NewNotFound(apiextensionsv1.Resource("customresourcedefinitions"), name)
	})

	require.NoError(t, deleteCRDsWith(t.Context(), crds.ApiextensionsV1().CustomResourceDefinitions(), dyn, names))

	finalizers := func(resource, name string) []string {
		u, err := dyn.Resource(controllerFinalizers[resource+".radapp.io"].resource).Namespace("app").Get(t.Context(), name, meta_v1.GetOptions{})
		require.NoError(t, err)
		return u.GetFinalizers()
	}
	require.Equal(t, []string{"example.com/keep"}, finalizers("deploymenttemplates", "deleting"))
	require.Equal(t, []string{reconciler.DeploymentTemplateFinalizer}, finalizers("deploymenttemplates", "live"))
	require.Empty(t, finalizers("deploymentresources", "child"))
	require.Equal(t, reconciler.DeploymentTemplateFinalizer, controllerFinalizers["deploymenttemplates.radapp.io"].finalizer)
	require.Equal(t, reconciler.DeploymentResourceFinalizer, controllerFinalizers["deploymentresources.radapp.io"].finalizer)
}

func newRadiusDynamicClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	listKinds := map[schema.GroupVersionResource]string{}
	for _, entry := range controllerFinalizers {
		listKinds[entry.resource] = entry.listKind
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)
}

func setCRDDeletionPoll(t *testing.T, interval, timeout time.Duration) {
	previousInterval, previousTimeout := crdDeletionPollInterval, crdDeletionTimeout
	crdDeletionPollInterval, crdDeletionTimeout = interval, timeout
	t.Cleanup(func() { crdDeletionPollInterval, crdDeletionTimeout = previousInterval, previousTimeout })
}

// Purge deletes only the namespaces that Radius created, never a namespace that existed before Radius used it, even
// when Radius added its managed-by label to that namespace.
func TestRadiusCreatedNamespaces(t *testing.T) {
	created := map[string]string{radiuskubernetes.LabelCreatedBy: radiuskubernetes.LabelCreatedByRadius}
	terminating := meta_v1.Now()
	f := k8sfake.NewClientset(
		&v1.Namespace{Name: "app-b", UID: "uid-b", Labels: created},
		&v1.Namespace{Name: "app-a", UID: "uid-a", Labels: created},
		&v1.Namespace{Name: "user", Labels: map[string]string{"team": "a"}},
		&v1.Namespace{Name: "adopted", Labels: map[string]string{radiuskubernetes.LabelManagedBy: radiuskubernetes.LabelManagedByRadiusRP}},
		&v1.Namespace{Name: "other-creator", Labels: map[string]string{radiuskubernetes.LabelCreatedBy: "someone-else"}},
		&v1.Namespace{Name: "default", Labels: created},
		&v1.Namespace{Name: "kube-system", Labels: created},
		&v1.Namespace{Name: "leaving", Labels: created, DeletionTimestamp: &terminating},
	)

	namespaces, err := radiusCreatedNamespaces(t.Context(), f)
	require.NoError(t, err)
	require.Equal(t, map[string]types.UID{"app-a": "uid-a", "app-b": "uid-b"}, namespaces)
}
