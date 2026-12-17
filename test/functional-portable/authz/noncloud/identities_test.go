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

package authz

import (
	"testing"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/test/rp"
)

const (
	recipeServiceAccount = "radius-recipe"
	// templateNamespace is the chart's default namespace for the per-environment template
	// service accounts.
	templateNamespace = "radius-deployers"
	// templateServiceAccount is a per-environment template identity. UCP creates each one on the
	// first token request for its environment, and no ClusterRoleBinding grants any of them,
	// so this name stands for every one whether or not it exists yet.
	templateServiceAccount = "radius-template-00000000000000000000"
	templateClusterRole    = "radius-template"
)

// testTemplateClusterRoleDenied acts as a broker-issued per-environment template identity and
// as the recipe identity and creates a ClusterRole with server-side dry run: the
// namespace-limited template identity is denied and the approved recipe identity is allowed. It
// also checks that no ClusterRoleBinding grants ClusterRole radius-template or the template
// namespace's service accounts. The identities exist only in authorization mode enforce.
func testTemplateClusterRoleDenied(t *testing.T) {
	options := rp.NewRPTestOptions(t)
	ctx := t.Context()
	mode := expectedInstalledMode(t)

	_, recipeErr := options.K8sClient.CoreV1().ServiceAccounts(radiusNamespace).Get(ctx, recipeServiceAccount, metav1.GetOptions{})
	_, namespaceErr := options.K8sClient.CoreV1().Namespaces().Get(ctx, templateNamespace, metav1.GetOptions{})
	if mode != authz.ModeEnforce {
		require.True(t, apierrors.IsNotFound(recipeErr), "expected no %s service account in %s mode, got %v", recipeServiceAccount, mode, recipeErr)
		require.True(t, apierrors.IsNotFound(namespaceErr), "expected no %s namespace in %s mode, got %v", templateNamespace, mode, namespaceErr)
		return
	}
	require.NoError(t, recipeErr)
	require.NoError(t, namespaceErr)

	bindings, err := options.K8sClient.RbacV1().ClusterRoleBindings().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for _, binding := range bindings.Items {
		require.NotEqual(t, templateClusterRole, binding.RoleRef.Name, "ClusterRoleBinding %s grants the template ClusterRole cluster-wide", binding.Name)
		for _, subject := range binding.Subjects {
			require.False(t, subject.Kind == rbacv1.ServiceAccountKind && subject.Namespace == templateNamespace,
				"ClusterRoleBinding %s grants template service account %s cluster-wide", binding.Name, subject.Name)
		}
	}

	createClusterRole := func(namespace, account string) error {
		cfg := rest.CopyConfig(options.K8sConfig)
		cfg.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + namespace + ":" + account,
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"},
		}
		client, err := k8s.NewForConfig(cfg)
		require.NoError(t, err)
		_, err = client.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-functional-identity-check"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}},
		}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}

	err = createClusterRole(templateNamespace, templateServiceAccount)
	require.True(t, apierrors.IsForbidden(err), "template identity: expected Forbidden, got %v", err)
	require.NoError(t, createClusterRole(radiusNamespace, recipeServiceAccount), "recipe identity")
}
