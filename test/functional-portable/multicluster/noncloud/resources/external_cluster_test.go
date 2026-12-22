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

// Package resource_test contains multi-cluster functional tests. These tests
// verify that an application deployed to an environment configured with an
// injected target kubeconfig (global.targetCluster.enabled) lands on an external
// (workload) cluster, while the Radius control plane runs on a separate cluster.
// Coverage spans all three deployment paths: Bicep recipes (Deployment Engine),
// Terraform recipes (cluster access resolver), and directly-rendered output
// resources (the applications-rp async worker).
//
// The tests are gated on the RADIUS_TEST_EXTERNAL_KUBECONFIG environment
// variable, which must point at the kubeconfig of the external cluster. When the
// variable is unset the tests skip, so they are inert in single-cluster runs.
package resource_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	kuberneteskeys "github.com/radius-project/radius/pkg/kubernetes"
)

// externalKubeconfigEnvVar is the environment variable the test harness sets to
// the path of the external (workload) cluster's kubeconfig. It mirrors the
// RADIUS_TARGET_KUBECONFIG contract Radius itself honors, but is consumed by the
// test (not Radius) to assert resources landed on the external cluster.
const externalKubeconfigEnvVar = "RADIUS_TEST_EXTERNAL_KUBECONFIG"

// externalClusterClients holds clients for the external (workload) cluster that
// recipes deploy to.
type externalClusterClients struct {
	clientset     *k8s.Clientset
	dynamicClient dynamic.Interface
}

// requireExternalCluster skips the test when RADIUS_TEST_EXTERNAL_KUBECONFIG is
// unset, and otherwise builds clients for the external cluster from the
// kubeconfig at that path.
func requireExternalCluster(t *testing.T) externalClusterClients {
	t.Helper()

	kubeconfigPath := os.Getenv(externalKubeconfigEnvVar)
	if kubeconfigPath == "" {
		t.Skipf("skipping multi-cluster test: %s is not set", externalKubeconfigEnvVar)
	}

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	require.NoErrorf(t, err, "failed to load external kubeconfig from %s=%q", externalKubeconfigEnvVar, kubeconfigPath)

	clientset, err := k8s.NewForConfig(config)
	require.NoError(t, err, "failed to create external cluster clientset")

	dynamicClient, err := dynamic.NewForConfig(config)
	require.NoError(t, err, "failed to create external cluster dynamic client")

	return externalClusterClients{clientset: clientset, dynamicClient: dynamicClient}
}

// requireNoPodsForResource asserts that the control-plane cluster has no pods
// carrying the selector labels for the given application and resource. It is the
// negative half of the multi-cluster assertion: a workload must land on the
// external cluster and must NOT appear on the control plane. A missing namespace
// on the control plane satisfies the assertion (no namespace implies no pods).
func requireNoPodsForResource(ctx context.Context, t *testing.T, clientset *k8s.Clientset, namespace, application, resourceName string) {
	t.Helper()

	selector := metav1.FormatLabelSelector(&metav1.LabelSelector{
		MatchLabels: kuberneteskeys.MakeSelectorLabels(application, resourceName),
	})

	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if apierrors.IsNotFound(err) {
		return
	}
	require.NoError(t, err, "failed to list pods on control-plane cluster")
	require.Emptyf(t, pods.Items,
		"expected no pods for %s/%s on the control-plane cluster (namespace %s); the workload must land only on the external cluster",
		application, resourceName, namespace)
}

// requireNoServicesInNamespace asserts that the control-plane cluster has no
// Services in the given namespace. A missing namespace satisfies the assertion
// (no namespace implies no Services).
func requireNoServicesInNamespace(ctx context.Context, t *testing.T, clientset *k8s.Clientset, namespace string) {
	t.Helper()

	svcs, err := clientset.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	require.NoError(t, err, "failed to list services on control-plane cluster")
	require.Emptyf(t, svcs.Items,
		"expected no services in namespace %s on the control-plane cluster; the workload must land on the external cluster",
		namespace)
}

// requireNoServicesForResource waits for Services carrying the application and resource labels to be deleted.
func requireNoServicesForResource(ctx context.Context, t *testing.T, clientset *k8s.Clientset, namespace, application, resourceName string) {
	t.Helper()

	selector := metav1.FormatLabelSelector(&metav1.LabelSelector{
		MatchLabels: kuberneteskeys.MakeSelectorLabels(application, resourceName),
	})

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		svcs, err := clientset.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if apierrors.IsNotFound(err) {
			return
		}
		if !assert.NoError(collect, err, "failed to list Services on external cluster") {
			return
		}
		assert.Emptyf(collect, svcs.Items,
			"expected no Services for %s/%s on the external cluster in namespace %s",
			application, resourceName, namespace)
	}, time.Minute, 5*time.Second)
}

// deleteExternalNamespacesOnCleanup deletes namespaces on the external cluster after the test and
// waits until they are gone. Radius never deletes the namespaces it creates, and a later run of
// the same test on the same install, such as the enforce pass after the dryRun pass, would adopt
// them instead of creating them. Applications RP records no UID for an adopted namespace, so in
// enforce UCP would not bind the environment's template identity there.
func deleteExternalNamespacesOnCleanup(t *testing.T, external externalClusterClients, namespaces ...string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
		defer cancel()
		for _, namespace := range namespaces {
			err := external.clientset.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("failed to delete namespace %s on the external cluster: %v", namespace, err)
			}
		}
		for _, namespace := range namespaces {
			assert.Eventuallyf(t, func() bool {
				_, err := external.clientset.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
				return apierrors.IsNotFound(err)
			}, 3*time.Minute, 2*time.Second, "namespace %s was not deleted from the external cluster", namespace)
		}
	})
}
