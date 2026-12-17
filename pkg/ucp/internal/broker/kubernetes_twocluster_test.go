//go:build !windows

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"os"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// externalKubeconfigEnvVar is the multi-cluster functional harness's gate (see
// test/functional-portable/multicluster/noncloud): the kubeconfig of a second,
// real cluster. The control-plane cluster is the default kubeconfig.
const externalKubeconfigEnvVar = "RADIUS_TEST_EXTERNAL_KUBECONFIG"

// TestRemoteTargetTwoClusters runs only in the multi-cluster environment. It
// proves that two real clusters have distinct identities, that the broker
// issues a working target token across them, and that the control-plane
// cluster presented as the target is denied.
func TestRemoteTargetTwoClusters(t *testing.T) {
	external := os.Getenv(externalKubeconfigEnvVar)
	if external == "" || testing.Short() {
		t.Skipf("requires two clusters: set %s to the external cluster's kubeconfig", externalKubeconfigEnvVar)
	}
	ctx := t.Context()
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	controlPlaneConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, &clientcmd.ConfigOverrides{}).ClientConfig()
	require.NoError(t, err)
	controlPlane, err := kubeutil.NewRuntimeClient(controlPlaneConfig)
	require.NoError(t, err)

	externalConfig, err := kubeutil.NewClientConfigForTargetCluster(external)
	require.NoError(t, err)
	externalClient, err := kubernetes.NewForConfig(externalConfig)
	require.NoError(t, err)
	identities := TargetIdentities{Namespace: "radius-broker-test", RecipeServiceAccount: "radius-recipe", TemplateNamespace: "radius-broker-test-deployers"}
	_, err = externalClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: identities.Namespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		// ctx (t.Context()) is already cancelled when cleanup runs.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		// The broker creates the template namespace. It never binds the pre-existing "default".
		for _, namespace := range []string{identities.Namespace, identities.TemplateNamespace} {
			err := externalClient.CoreV1().Namespaces().Delete(cleanupCtx, namespace, metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete namespace %s on the external cluster: %v", namespace, err)
			}
		}
	})
	_, err = externalClient.CoreV1().ServiceAccounts(identities.Namespace).Create(ctx,
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: identities.RecipeServiceAccount}}, metav1.CreateOptions{})
	require.NoError(t, err)

	newBroker := func(t *testing.T, targetKubeconfig string) *brokerFixture {
		t.Helper()
		t.Setenv(kubeutil.TargetKubeconfigEnvVar, targetKubeconfig)
		return kubeconfigFixture(t, targetKubeconfig, "default", "", controlPlane, identities)
	}

	t.Run("issues a token for the external cluster", func(t *testing.T) {
		consumer := consumerFor(t, newBroker(t, external))
		require.Equal(t, "system:serviceaccount:radius-broker-test-deployers:"+TemplateServiceAccountName(environmentID), username(t, consumer))
	})

	t.Run("denies the control-plane cluster presented as the target", func(t *testing.T) {
		controlPlaneKubeconfig := loading.GetDefaultFilename()
		if path := os.Getenv("KUBECONFIG"); path != "" {
			controlPlaneKubeconfig = path
		}
		_, err := os.Stat(controlPlaneKubeconfig)
		require.NoError(t, err, "the alias case needs the control-plane kubeconfig as a single file")
		f := newBroker(t, controlPlaneKubeconfig)
		_, err = f.broker.KubernetesToken(f.ctx, f.grant)
		denialCode(t, err, v1.CodeCredentialIssuanceDenied)
	})
}
