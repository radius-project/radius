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

package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uuid"

	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	RadiusSystemNamespace = "radius-system"
)

// GetMagpieImage creates a string with the default Docker registry and image tag for MagpieGo.
func GetMagpieImage() string {
	defaultDockerReg, imageTag := SetDefault()
	magpieImage := "magpieimage=" + defaultDockerReg + "/magpiego:" + imageTag
	return magpieImage
}

// GetMagpieTag sets a default image tag and returns a string with the format "magpietag=<imageTag>"
func GetMagpieTag() string {
	_, imageTag := SetDefault()
	magpietag := "magpietag=" + imageTag
	return magpietag
}

// GetOIDCIssuer gets the OIDC Issuer URI from the environment variable FUNCTEST_OIDC_ISSUER or
// a default value if the environment variable is empty.
func GetOIDCIssuer() string {
	oidcIssuer := os.Getenv("FUNCTEST_OIDC_ISSUER")
	if oidcIssuer == "" {
		return "oidcIssuer=https://radiusoidc.blob.core.windows.net/kubeoidc/"
	}
	return "oidcIssuer=" + oidcIssuer
}

// SetDefault sets the default Docker registry and image tag if they are not already set in the environment.
func SetDefault() (string, string) {
	dockerRegistry := os.Getenv("DOCKER_REGISTRY")
	imageTag := os.Getenv("REL_VERSION")
	if dockerRegistry == "" {
		dockerRegistry = "ghcr.io/radius-project"
	}
	if imageTag == "" {
		imageTag = "test-local"
	}

	return dockerRegistry, imageTag
}

type ProxyMetadata struct {
	Hostname string
	Status   string
}

// GetBicepRecipeRegistry returns the default recipe registry if one is not set in the environment.
func GetBicepRecipeRegistry() string {
	defaultRecipeRegistry := os.Getenv("BICEP_RECIPE_REGISTRY")
	if defaultRecipeRegistry == "" {
		defaultRecipeRegistry = "ghcr.io/radius-project"
	}

	return "registry=" + defaultRecipeRegistry
}

// GetBicepRecipeVersion returns the version of the Bicep recipe to be used, either from the environment variable or the
// default value "latest".
func GetBicepRecipeVersion() string {
	defaultVersion := os.Getenv("BICEP_RECIPE_TAG_VERSION")
	if defaultVersion == "" {
		defaultVersion = "latest"
	}

	return "version=" + defaultVersion
}

// GetTerraformRecipeModuleServerURL gets the terraform module server to use in tests from the environment variable
// TF_RECIPE_MODULE_SERVER_URL. If the environment variable is not set, it uses the default value
// for local testing (http://localhost:8999).
//
// The data is returned in bicep parameter format using the parameter name 'moduleServer'. The return value of this
// function can be used as a parameter to 'rad deploy'.
//
// Example:
//
//	moduleServer=http://localhost:8999.
func GetTerraformRecipeModuleServerURL() string {
	u := os.Getenv("TF_RECIPE_MODULE_SERVER_URL")
	if u == "" {
		return "moduleServer=http://localhost:8999"
	}
	return "moduleServer=" + u
}

// GetTerraformPrivateModuleSource gets the terraform private git module source to use in tests from the environment variable TF_RECIPE_PRIVATE_GIT_SOURCE.
func GetTerraformPrivateModuleSource() string {
	u := os.Getenv("TF_RECIPE_PRIVATE_GIT_SOURCE")
	if u == "" {
		return "privateGitModule=git::https://github.com/radius-project/terraform-private-modules//kubernetes-redis"
	}
	return "privateGitModule=" + u
}

// GetGitPAT gets the personal access token for the git account private modules are stored.
func GetGitPAT() string {
	u := os.Getenv("GH_TOKEN")
	return "pat=" + u
}

// GetAWSAccountId retrieves the AWS Account ID from the environment and returns it as a string.
func GetAWSAccountId() string {
	awsAccountId := os.Getenv("AWS_ACCOUNT_ID")
	return "awsAccountId=" + awsAccountId
}

// GetAWSRegion returns the AWS region from the environment variable "AWS_REGION".
func GetAWSRegion() string {
	awsRegion := os.Getenv("AWS_REGION")
	return "awsRegion=" + awsRegion
}

// GetHTTPProxyMetadata finds the fqdn set on the root HTTPProxy of the specified application and the current status
// (e.g. "Valid", "Invalid"). It returns an error if the root proxy is not found.
func GetHTTPProxyMetadata(ctx context.Context, client runtime_client.Client, namespace, application string) (*ProxyMetadata, error) {
	httpproxies, err := GetHTTPProxyList(ctx, client, namespace, application)
	if err != nil {
		return nil, fmt.Errorf("could not retrieve list of cluster HTTPProxies: %w", err)
	}

	for _, httpProxy := range httpproxies.Items {
		if httpProxy.Spec.VirtualHost != nil {
			// Found a root proxy
			return &ProxyMetadata{
				Hostname: httpProxy.Spec.VirtualHost.Fqdn,
				Status:   httpProxy.Status.Description,
			}, nil
		}
	}

	return nil, fmt.Errorf("could not find root proxy in list of cluster HTTPProxies")
}

// GetHTTPProxyList returns a list of HTTPProxies for the specified application. It returns an
// error if the list cannot be retrieved.
func GetHTTPProxyList(ctx context.Context, client runtime_client.Client, namespace, application string) (*contourv1.HTTPProxyList, error) {
	var httpproxies contourv1.HTTPProxyList

	label, err := labels.Parse(fmt.Sprintf("radapp.io/application=%s", application))
	if err != nil {
		return nil, err
	}

	err = client.List(ctx, &httpproxies, &runtime_client.ListOptions{
		Namespace:     namespace,
		LabelSelector: label,
	})
	if err != nil {
		return nil, err
	}

	return &httpproxies, nil
}

// ExposeIngress creates a port-forward session and sends the (assigned) local port to portChan. It exposes a pod
// in the RadiusSystemNamespace with the selector "app.kubernetes.io/component=envoy" on the given remotePort
// and returns the port number and an error if any.
func ExposeIngress(t *testing.T, ctx context.Context, client *k8s.Clientset, config *rest.Config, remotePort int, stopChan chan struct{}, portChan chan int, errorChan chan error) {
	selector := "app.kubernetes.io/component=envoy"
	ExposePod(t, ctx, client, config, RadiusSystemNamespace, selector, remotePort, stopChan, portChan, errorChan)
}

// ExposePod creates a port-forward session. It finds a running and ready pod matching the given selector, creates
// an API Server URL, sets up a port-forwarder, and sends the assigned port to the portChan channel.
func ExposePod(t *testing.T, ctx context.Context, client *k8s.Clientset, config *rest.Config, namespace string, selector string, remotePort int, stopChan chan struct{}, portChan chan int, errorChan chan error) {
	pod, err := findReadyPod(ctx, client, namespace, selector)
	if err != nil {
		errorChan <- err
		return
	}

	// Create API Server URL using pod name
	url := client.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(pod.Namespace).
		Name(pod.Name).
		SubResource("portforward").URL()

	transport, upgrader, err := spdy.RoundTripperFor(config)
	if err != nil {
		errorChan <- err
		return
	}

	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)

	tw := TestWriter{t}
	out, errOut := tw, tw

	readyChan := make(chan struct{})
	forwarder, err := portforward.New(dialer, []string{fmt.Sprintf(":%d", remotePort)}, stopChan, readyChan, out, errOut)
	if err != nil {
		errorChan <- err
		return
	}

	runPortForward(ctx, forwarder, stopChan, readyChan, portChan, errorChan)
}

// findReadyPod returns the first pod matching selector that is running, ready, and not being deleted. A selector
// can match pods that cannot serve a port-forward, such as a DaemonSet pod stuck Pending on a full node, so the
// error lists every candidate's state.
func findReadyPod(ctx context.Context, client k8s.Interface, namespace string, selector string) (*corev1.Pod, error) {
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}

	if len(pods.Items) == 0 {
		return nil, fmt.Errorf("no pods exist for selector: %s", selector)
	}

	candidates := make([]string, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if isPodReady(pod) {
			return pod, nil
		}
		candidates = append(candidates, describePod(pod))
	}

	return nil, fmt.Errorf("no running and ready pods for selector %s in namespace %s: %s", selector, namespace, strings.Join(candidates, "; "))
}

// isPodReady checks the PodReady condition, not container statuses: when a node goes NotReady, Kubernetes sets
// PodReady to False but leaves each container's Ready flag unchanged.
func isPodReady(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil &&
		pod.Status.Phase == corev1.PodRunning &&
		podReadyConditionStatus(pod) == corev1.ConditionTrue
}

func podReadyConditionStatus(pod *corev1.Pod) corev1.ConditionStatus {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status
		}
	}

	return ""
}

func readyContainerCount(pod *corev1.Pod) int {
	ready := 0
	for _, status := range pod.Status.ContainerStatuses {
		if status.Ready {
			ready++
		}
	}

	return ready
}

func describePod(pod *corev1.Pod) string {
	node := pod.Spec.NodeName
	if node == "" {
		node = "<none>"
	}

	readyCondition := string(podReadyConditionStatus(pod))
	if readyCondition == "" {
		readyCondition = "<none>"
	}

	description := fmt.Sprintf("%s (phase %s, node %s, Ready condition %s, containers ready %d/%d", pod.Name, pod.Status.Phase, node, readyCondition, readyContainerCount(pod), len(pod.Spec.Containers))
	if pod.DeletionTimestamp != nil {
		description += ", terminating"
	}

	return description + ")"
}

type portForwardRunner interface {
	ForwardPorts() error
	GetPorts() ([]portforward.ForwardedPort, error)
}

var errPortForwardStopped = errors.New("port-forwarder stopped unexpectedly")

func runPortForward(ctx context.Context, forwarder portForwardRunner, stopChan <-chan struct{}, readyChan <-chan struct{}, portChan chan<- int, errorChan chan<- error) {
	forwardResultChan := make(chan error, 1)
	go func() {
		forwardResultChan <- forwarder.ForwardPorts()
	}()

	select {
	case <-readyChan:
	case err := <-forwardResultChan:
		sendPortForwardError(stopChan, errorChan, err)
		return
	case <-ctx.Done():
		sendPortForwardError(stopChan, errorChan, ctx.Err())
		return
	case <-stopChan:
		return
	}

	ports, err := forwarder.GetPorts()
	if err != nil {
		sendPortForwardError(stopChan, errorChan, err)
		return
	}
	if len(ports) == 0 {
		sendPortForwardError(stopChan, errorChan, errors.New("port-forwarder returned no ports"))
		return
	}

	select {
	case portChan <- int(ports[0].Local):
	case err := <-forwardResultChan:
		sendPortForwardError(stopChan, errorChan, err)
		return
	case <-ctx.Done():
		sendPortForwardError(stopChan, errorChan, ctx.Err())
		return
	case <-stopChan:
		return
	}

	select {
	case err := <-forwardResultChan:
		sendPortForwardError(stopChan, errorChan, err)
	case <-ctx.Done():
	case <-stopChan:
	}
}

func sendPortForwardError(stopChan <-chan struct{}, errorChan chan<- error, err error) {
	if err == nil {
		err = errPortForwardStopped
	}

	select {
	case <-stopChan:
		return
	default:
	}

	select {
	case errorChan <- err:
	case <-stopChan:
	}
}

// IsMapSubSet returns true if the expectedMap is a subset of the actualMap
func IsMapSubSet(expectedMap map[string]string, actualMap map[string]string) bool {
	if len(expectedMap) > len(actualMap) {
		return false
	}

	for k1, v1 := range expectedMap {
		v2, ok := actualMap[k1]
		if !(ok && strings.EqualFold(v1, v2)) {
			return false
		}

	}

	return true
}

// IsMapNonIntersecting returns true if the notExpectedMap and actualMap do not have any keys in common
func IsMapNonIntersecting(notExpectedMap map[string]string, actualMap map[string]string) bool {
	for k1 := range notExpectedMap {
		if _, ok := actualMap[k1]; ok {
			return false
		}
	}

	return true
}

type TestWriter struct {
	t *testing.T
}

// TestWriter.Write writes the given byte slice to the test log.
func (tw TestWriter) Write(p []byte) (n int, err error) {
	tw.t.Log(string(p))
	return len(p), nil
}

// WriteBicepParameterFile writes a Bicep parameter file to a temporary file and returns the path to the file.
// The temporary file will be removed when the test finishes.
func WriteBicepParameterFile(t *testing.T, data map[string]any) string {
	file := filepath.Join(t.TempDir(), uuid.New().String()+".json")

	values := map[string]any{}
	for key, value := range data {
		values[key] = map[string]any{
			"value": value,
		}
	}

	params := map[string]any{
		"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentParameters.json#",
		"contentVersion": "1.0.0.0",
		"parameters":     values,
	}

	text, err := json.MarshalIndent(params, "", "  ")
	require.NoError(t, err)

	t.Logf("Writing parameters file to: %s\n\n%s", file, text)

	err = os.WriteFile(file, []byte(text), os.FileMode(0755))
	require.NoError(t, err)
	return file
}

// GetCreationTimestamp returns the elapsed time since the Unix epoch in seconds.
func GetCreationTimestamp() string {
	return fmt.Sprintf("%d", time.Now().Unix())
}

// GetDockerRegistry returns the Docker registry from the environment variable DOCKER_REGISTRY or the default value
// "ghcr.io/radius-project".
func GetDockerRegistry() string {
	regName := os.Getenv("DOCKER_REGISTRY")
	if regName == "" {
		return "ghcr.io/radius-project"
	}
	return regName
}

// GetPodLogs retrieves logs from a specific pod and container.
func GetPodLogs(ctx context.Context, client k8s.Interface, namespace, podName, containerName string) (string, error) {
	req := client.CoreV1().Pods(namespace).GetLogs(podName, &corev1.PodLogOptions{
		Container: containerName,
	})

	logs, err := req.Stream(ctx)
	if err != nil {
		return "", err
	}
	defer logs.Close()

	contents, err := io.ReadAll(logs)
	if err != nil {
		return "", err
	}

	return string(contents), nil
}

// GetK8sClient returns a Kubernetes client for testing.
// This is a simplified version that relies on the test framework's existing client setup.
func GetK8sClient(t *testing.T) k8s.Interface {
	// Try in-cluster config first (for CI environments)
	config, err := rest.InClusterConfig()
	if err != nil {
		// Fall back to kubeconfig (for local development)
		kubeconfig := os.Getenv("KUBECONFIG")
		if kubeconfig == "" {
			kubeconfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
		}
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			t.Skipf("Skipping test: cannot get Kubernetes config: %v", err)
			return nil
		}
	}

	client, err := k8s.NewForConfig(config)
	require.NoError(t, err, "Failed to create Kubernetes client")

	return client
}
