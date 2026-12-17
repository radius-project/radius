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

package resource_test

import (
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/test/rp"
)

// Test_MultiCluster_TargetIdentity pairs a real external cluster with an alias of the
// control-plane cluster. Only different live kube-system Namespace UIDs establish that a
// deployment target is separate: the external cluster's control-plane-named namespace is not
// protected, the same namespace through a second address of the control-plane cluster stays
// protected, and an unreadable target is an error rather than proof of separation. The
// credential broker refuses Kubernetes tokens for a protected namespace.
//
// It is skipped when RADIUS_TEST_EXTERNAL_KUBECONFIG is unset.
func Test_MultiCluster_TargetIdentity(t *testing.T) {
	requireExternalCluster(t)
	externalConfig, err := clientcmd.BuildConfigFromFlags("", os.Getenv(externalKubeconfigEnvVar))
	require.NoError(t, err)
	controlPlaneConfig := rp.NewRPTestOptions(t).K8sConfig
	// DeploymentTargetAuthorization compares identities only when a target kubeconfig is set.
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, os.Getenv(externalKubeconfigEnvVar))

	newClient := func(config *rest.Config) runtime_client.Client {
		client, err := runtime_client.New(config, runtime_client.Options{})
		require.NoError(t, err)
		return client
	}
	controlPlane := newClient(controlPlaneConfig)
	opts := authz.Options{Mode: authz.ModeEnforce}
	namespace := opts.EffectiveControlPlaneNamespace()
	ctx := t.Context()

	t.Run("external cluster is separate", func(t *testing.T) {
		got, err := kubeutil.DeploymentTargetAuthorization(ctx, opts, controlPlane, newClient(externalConfig), "", "", namespace)
		require.NoError(t, err)
		require.True(t, got.TargetClusterIsDistinct)
		require.False(t, got.IsControlPlaneNamespace(namespace))
	})

	t.Run("alias of the control-plane cluster stays protected", func(t *testing.T) {
		got, err := kubeutil.DeploymentTargetAuthorization(ctx, opts, controlPlane, newClient(aliasConfig(t, controlPlaneConfig)), "", "", namespace)
		require.NoError(t, err)
		require.False(t, got.TargetClusterIsDistinct)
		require.True(t, got.IsControlPlaneNamespace(namespace))
	})

	t.Run("unreadable target identity is not separation", func(t *testing.T) {
		anonymous := rest.AnonymousClientConfig(externalConfig)
		anonymous.BearerToken = "not-a-valid-token"
		got, err := kubeutil.DeploymentTargetAuthorization(ctx, opts, controlPlane, newClient(anonymous), "", "", namespace)
		require.Error(t, err)
		require.True(t, got.IsControlPlaneNamespace(namespace))
	})
}

// Test_MultiCluster_TargetProvisioning verifies that, after an install moves to enforce, UCP
// created the shared target-cluster identities: ServiceAccount radius-recipe in the release
// namespace, its ClusterRoleBinding to the chart default cluster-admin, and ClusterRole
// radius-template. It runs only when AUTHZ_EXPECTED_MODE is enforce.
func Test_MultiCluster_TargetProvisioning(t *testing.T) {
	if os.Getenv("AUTHZ_EXPECTED_MODE") != string(authz.ModeEnforce) {
		t.Skip("skipping: AUTHZ_EXPECTED_MODE is not enforce")
	}
	external := requireExternalCluster(t).clientset
	ctx := t.Context()
	// UCP prepares the target in the background at startup; allow it time to finish.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := external.CoreV1().ServiceAccounts("radius-system").Get(ctx, "radius-recipe", metav1.GetOptions{})
		assert.NoError(c, err)
		binding, err := external.RbacV1().ClusterRoleBindings().Get(ctx, "radius-recipe-cluster-admin", metav1.GetOptions{})
		if assert.NoError(c, err) {
			assert.Equal(c, "cluster-admin", binding.RoleRef.Name)
			assert.Len(c, binding.Subjects, 1)
		}
		role, err := external.RbacV1().ClusterRoles().Get(ctx, "radius-template", metav1.GetOptions{})
		if assert.NoError(c, err) {
			assert.Equal(c, "ucp", role.Labels["app.kubernetes.io/managed-by"])
		}
	}, 3*time.Minute, 5*time.Second)
}

// aliasConfig returns config with its server reached through a different loopback name, as a
// kubeconfig that points back at the same cluster would.
func aliasConfig(t *testing.T, config *rest.Config) *rest.Config {
	t.Helper()
	server, err := url.Parse(config.Host)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(server.Host)
	require.NoError(t, err)
	switch host {
	case "127.0.0.1":
		host = "localhost"
	case "localhost":
		host = "127.0.0.1"
	default:
		t.Skipf("control-plane server %s has no loopback alias", config.Host)
	}
	alias := rest.CopyConfig(config)
	if alias.TLSClientConfig.ServerName == "" {
		alias.TLSClientConfig.ServerName = server.Hostname()
	}
	server.Host = net.JoinHostPort(host, port)
	alias.Host = server.String()
	return alias
}
