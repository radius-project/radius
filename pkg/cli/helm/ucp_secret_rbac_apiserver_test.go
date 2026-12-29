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
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	controllerclient "sigs.k8s.io/controller-runtime/pkg/client"
	runtimelog "sigs.k8s.io/controller-runtime/pkg/log"
	sigsyaml "sigs.k8s.io/yaml"

	secretkubernetes "github.com/radius-project/radius/pkg/components/secret/kubernetes"
)

// TestUCPSecretRBAC_APIServer applies the UCP RBAC that the chart renders and checks, against a real API server, that
// UCP's credential client still saves, updates, reads and deletes its credentials in radius-system in every mode, and
// that in enforce UCP can no longer read Secrets in other namespaces, such as a cert-manager CA signing Secret.
func TestUCPSecretRBAC_APIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	runtimelog.SetLogger(logr.Discard())
	kubeconfig, admin := startTestAPIServer(t)
	config := newTestRESTConfig(t, kubeconfig)
	for _, namespace := range []string{RadiusSystemNamespace, "cert-manager"} {
		_, err := admin.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	_, err := admin.CoreV1().Secrets("cert-manager").Create(t.Context(),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "radius-ca"}, Data: map[string][]byte{"tls.key": []byte("key")}}, metav1.CreateOptions{})
	require.NoError(t, err)

	tests := []struct {
		name         string
		values       map[string]any
		clusterWide  bool
		roleRendered bool
	}{
		{name: "off", values: map[string]any{}, clusterWide: true},
		{name: "dryRun", values: authzDryRunValues, clusterWide: true},
		{name: "enforce", values: authzOnValues, roleRendered: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.roleRendered, applyUCPRBAC(t, admin, renderStageTestManifest(t, tt.values)))

			impersonated := *config
			impersonated.Impersonate.UserName = fmt.Sprintf("system:serviceaccount:%s:ucp", RadiusSystemNamespace)
			kube, err := controllerclient.New(&impersonated, controllerclient.Options{Scheme: scheme.Scheme})
			require.NoError(t, err)
			credentials := &secretkubernetes.Client{K8sClient: kube}

			ucp, err := kubernetes.NewForConfig(&impersonated)
			require.NoError(t, err)
			// The authorizer sees the new RBAC objects a moment after they are created.
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				_, err := ucp.CoreV1().Secrets("cert-manager").Get(t.Context(), "radius-ca", metav1.GetOptions{})
				if tt.clusterWide {
					assert.NoError(c, err)
				} else {
					assert.True(c, apierrors.IsForbidden(err), "expected Forbidden, got %v", err)
				}
			}, 10*time.Second, 50*time.Millisecond)

			name := "azure-azurecloud-default-" + strings.ToLower(tt.name)
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.NoError(c, credentials.Save(t.Context(), name, []byte(`{"v":1}`)))
			}, 10*time.Second, 50*time.Millisecond)
			require.NoError(t, credentials.Save(t.Context(), name, []byte(`{"v":2}`)))
			value, err := credentials.Get(t.Context(), name)
			require.NoError(t, err)
			require.JSONEq(t, `{"v":2}`, string(value))
			require.NoError(t, credentials.Delete(t.Context(), name))

			// UCP never lists or watches Secrets, in any mode.
			_, err = ucp.CoreV1().Secrets(RadiusSystemNamespace).List(t.Context(), metav1.ListOptions{})
			require.True(t, apierrors.IsForbidden(err), "expected Forbidden, got %v", err)
		})
	}
}

// applyUCPRBAC replaces the RBAC objects of templates/ucp/rbac.yaml in the cluster with those in manifest, and reports
// whether manifest has the ucp-secrets Role.
func applyUCPRBAC(t *testing.T, admin kubernetes.Interface, manifest string) bool {
	t.Helper()
	ctx := t.Context()
	rbac := admin.RbacV1()
	_ = rbac.ClusterRoles().Delete(ctx, "ucp", metav1.DeleteOptions{})
	_ = rbac.ClusterRoleBindings().Delete(ctx, "ucp", metav1.DeleteOptions{})
	_ = rbac.Roles(RadiusSystemNamespace).Delete(ctx, "ucp-secrets", metav1.DeleteOptions{})
	_ = rbac.RoleBindings(RadiusSystemNamespace).Delete(ctx, "ucp-secrets", metav1.DeleteOptions{})

	roleRendered := false
	for _, document := range releaseutil.SplitManifests(manifest) {
		if !strings.Contains(document, "# Source: radius/templates/ucp/rbac.yaml") {
			continue
		}
		var meta metav1.TypeMeta
		require.NoError(t, sigsyaml.Unmarshal([]byte(document), &meta))
		var err error
		switch meta.Kind {
		case "ClusterRole":
			var object rbacv1.ClusterRole
			require.NoError(t, sigsyaml.Unmarshal([]byte(document), &object))
			_, err = rbac.ClusterRoles().Create(ctx, &object, metav1.CreateOptions{})
		case "ClusterRoleBinding":
			var object rbacv1.ClusterRoleBinding
			require.NoError(t, sigsyaml.Unmarshal([]byte(document), &object))
			_, err = rbac.ClusterRoleBindings().Create(ctx, &object, metav1.CreateOptions{})
		case "Role":
			var object rbacv1.Role
			require.NoError(t, sigsyaml.Unmarshal([]byte(document), &object))
			if object.Name != "ucp-secrets" {
				continue
			}
			roleRendered = true
			_, err = rbac.Roles(object.Namespace).Create(ctx, &object, metav1.CreateOptions{})
		case "RoleBinding":
			var object rbacv1.RoleBinding
			require.NoError(t, sigsyaml.Unmarshal([]byte(document), &object))
			if object.Name != "ucp-secrets" {
				continue
			}
			_, err = rbac.RoleBindings(object.Namespace).Create(ctx, &object, metav1.CreateOptions{})
		}
		require.NoError(t, err)
	}
	return roleRendered
}
