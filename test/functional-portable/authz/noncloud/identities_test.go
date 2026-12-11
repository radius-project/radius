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
	templateServiceAccount = "radius-template"
	recipeServiceAccount   = "radius-recipe"
)

// testTemplateClusterRoleDenied acts as the broker-issued template and recipe identities and
// creates a ClusterRole with server-side dry run: the namespace-limited template identity is
// denied and the approved recipe identity is allowed. The identities exist only in authorization
// mode enforce.
func testTemplateClusterRoleDenied(t *testing.T) {
	options := rp.NewRPTestOptions(t)
	ctx := t.Context()
	mode := expectedInstalledMode(t)

	for _, account := range []string{templateServiceAccount, recipeServiceAccount} {
		_, err := options.K8sClient.CoreV1().ServiceAccounts(radiusNamespace).Get(ctx, account, metav1.GetOptions{})
		if mode != authz.ModeEnforce {
			require.True(t, apierrors.IsNotFound(err), "expected no %s service account in %s mode, got %v", account, mode, err)
			continue
		}
		require.NoError(t, err)
	}
	if mode != authz.ModeEnforce {
		return
	}

	createClusterRole := func(account string) error {
		cfg := rest.CopyConfig(options.K8sConfig)
		cfg.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + radiusNamespace + ":" + account,
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + radiusNamespace, "system:authenticated"},
		}
		client, err := k8s.NewForConfig(cfg)
		require.NoError(t, err)
		_, err = client.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-functional-identity-check"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}},
		}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}

	err := createClusterRole(templateServiceAccount)
	require.True(t, apierrors.IsForbidden(err), "template identity: expected Forbidden, got %v", err)
	require.NoError(t, createClusterRole(recipeServiceAccount), "recipe identity")
}
