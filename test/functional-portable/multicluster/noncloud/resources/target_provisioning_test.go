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

package resource_test

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// expectTargetProvisionedEnvVar is set by the workflow only after the install
// switches to enforce, when UCP must have provisioned the shared target identities.
const expectTargetProvisionedEnvVar = "RADIUS_TEST_EXPECT_TARGET_PROVISIONED"

// Test_MultiCluster_TargetProvisioning verifies that, in enforce, UCP created the
// shared identities on the target cluster that existing installs previously had
// to apply by hand: the radius-recipe ServiceAccount, its ClusterRoleBinding and
// ClusterRole radius-template.
func Test_MultiCluster_TargetProvisioning(t *testing.T) {
	if os.Getenv(expectTargetProvisionedEnvVar) != "true" {
		t.Skipf("skipping: %s is not true", expectTargetProvisionedEnvVar)
	}
	external := requireExternalCluster(t)
	// The CI install uses the chart defaults: the release namespace and cluster-admin.
	const namespace, role = "radius-system", "cluster-admin"
	ctx := t.Context()
	const managedBy = "app.kubernetes.io/managed-by"

	// UCP prepares the target in the background at startup; allow it time to finish.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := external.clientset.CoreV1().ServiceAccounts(namespace).Get(ctx, "radius-recipe", metav1.GetOptions{})
		if !assert.NoError(c, err, "ServiceAccount %s/radius-recipe", namespace) {
			return
		}

		binding, err := external.clientset.RbacV1().ClusterRoleBindings().Get(ctx, "radius-recipe-"+role, metav1.GetOptions{})
		if !assert.NoError(c, err, "ClusterRoleBinding radius-recipe-%s", role) {
			return
		}
		assert.Equal(c, role, binding.RoleRef.Name)
		if !assert.Len(c, binding.Subjects, 1) {
			return
		}
		assert.Equal(c, "radius-recipe", binding.Subjects[0].Name)
		assert.Equal(c, namespace, binding.Subjects[0].Namespace)

		clusterRole, err := external.clientset.RbacV1().ClusterRoles().Get(ctx, "radius-template", metav1.GetOptions{})
		if !assert.NoError(c, err, "ClusterRole radius-template") {
			return
		}
		assert.Equal(c, "ucp", clusterRole.Labels[managedBy])
		assert.NotEmpty(c, clusterRole.Rules)
	}, 3*time.Minute, 5*time.Second)
}
