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

package testutil

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	armrest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/validator"
)

func TestGetPodLogsDrainsResponse(t *testing.T) {
	expected := strings.Repeat("a", 1024*1024) + "end-of-logs"
	requests := make(chan *http.Request, 1)
	writeErrors := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests <- request
		_, err := response.Write([]byte(expected))
		writeErrors <- err
	}))
	t.Cleanup(server.Close)

	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)

	actual, err := GetPodLogs(t.Context(), client, "test-namespace", "test-pod", "test-container")
	require.NoError(t, err)
	require.Equal(t, expected, actual)
	require.NoError(t, <-writeErrors)

	request := <-requests
	require.Equal(t, "/api/v1/namespaces/test-namespace/pods/test-pod/log", request.URL.Path)
	require.Equal(t, "test-container", request.URL.Query().Get("container"))
}

func TestTestImageReferences(test *testing.T) {
	testCases := []struct {
		name             string
		registry         string
		tag              string
		expectedRegistry string
		expectedTag      string
	}{
		{
			name:             "local default does not follow a release alias",
			expectedRegistry: "ghcr.io/radius-project",
			expectedTag:      "test-local",
		},
		{
			name:             "test run identity is preserved",
			registry:         "localhost:5000",
			tag:              "test-functional-123-2",
			expectedRegistry: "localhost:5000",
			expectedTag:      "test-functional-123-2",
		},
	}
	for _, testCase := range testCases {
		test.Run(testCase.name, func(test *testing.T) {
			test.Setenv("DOCKER_REGISTRY", testCase.registry)
			test.Setenv("REL_VERSION", testCase.tag)
			registry, tag := SetDefault()
			require.Equal(test, testCase.expectedRegistry, registry)
			require.Equal(test, testCase.expectedTag, tag)
			require.Equal(test, "magpieimage="+registry+"/magpiego:"+tag, GetMagpieImage())
			require.Equal(test, "magpietag="+tag, GetMagpieTag())
		})
	}
}

func TestFindReadyPod(t *testing.T) {
	t.Parallel()

	const (
		namespace = RadiusSystemNamespace
		selector  = "app.kubernetes.io/component=envoy"
	)
	envoyLabels := map[string]string{"app.kubernetes.io/component": "envoy"}

	newPod := func(name string, podLabels map[string]string, phase corev1.PodPhase, node string, ready ...bool) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: podLabels},
			Spec:       corev1.PodSpec{NodeName: node},
			Status:     corev1.PodStatus{Phase: phase},
		}
		allReady := true
		for i, containerReady := range ready {
			containerName := fmt.Sprintf("c%d", i)
			pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: containerName})
			if phase == corev1.PodRunning {
				pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: containerName, Ready: containerReady})
			}
			allReady = allReady && containerReady
		}
		// Like the kubelet, only report the Ready condition once the pod is running on a node.
		if phase == corev1.PodRunning {
			readyStatus := corev1.ConditionFalse
			if allReady {
				readyStatus = corev1.ConditionTrue
			}
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}}
		}
		return pod
	}

	// When a node goes NotReady, Kubernetes sets PodReady to False but leaves container statuses unchanged.
	newPodOnNotReadyNode := func(name string) *corev1.Pod {
		pod := newPod(name, envoyLabels, corev1.PodRunning, "node-3", true, true)
		pod.Status.Conditions[0].Status = corev1.ConditionFalse
		return pod
	}

	terminating := newPod("contour-envoy-ccc", envoyLabels, corev1.PodRunning, "node-2", true, true)
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	terminating.Finalizers = []string{"test/finalizer"}

	tests := []struct {
		name    string
		pods    []*corev1.Pod
		listErr error
		want    string
		wantErr string
	}{
		{
			name: "skips pending pod that sorts first",
			pods: []*corev1.Pod{
				newPod("contour-envoy-aaa", envoyLabels, corev1.PodPending, "", false, false),
				newPod("contour-envoy-bbb", envoyLabels, corev1.PodRunning, "node-1", true, true),
			},
			want: "contour-envoy-bbb",
		},
		{
			name: "skips pod on not ready node with all containers ready",
			pods: []*corev1.Pod{
				newPodOnNotReadyNode("contour-envoy-aaa"),
				newPod("contour-envoy-bbb", envoyLabels, corev1.PodRunning, "node-1", true, true),
			},
			want: "contour-envoy-bbb",
		},
		{
			name: "ignores ready pod outside selector",
			pods: []*corev1.Pod{
				newPod("contour-aaa", map[string]string{"app.kubernetes.io/component": "contour"}, corev1.PodRunning, "node-1", true),
				newPod("contour-envoy-aaa", envoyLabels, corev1.PodPending, "", false, false),
				newPod("contour-envoy-bbb", envoyLabels, corev1.PodRunning, "node-1", true, true),
			},
			want: "contour-envoy-bbb",
		},
		{
			name: "no ready pods lists every candidate",
			pods: []*corev1.Pod{
				newPod("contour-envoy-aaa", envoyLabels, corev1.PodPending, "", false, false),
				newPod("contour-envoy-bbb", envoyLabels, corev1.PodRunning, "node-1", true, false),
				terminating,
				newPodOnNotReadyNode("contour-envoy-ddd"),
			},
			wantErr: "no running and ready pods for selector app.kubernetes.io/component=envoy in namespace radius-system: " +
				"contour-envoy-aaa (phase Pending, node <none>, Ready condition <none>, containers ready 0/2); " +
				"contour-envoy-bbb (phase Running, node node-1, Ready condition False, containers ready 1/2); " +
				"contour-envoy-ccc (phase Running, node node-2, Ready condition True, containers ready 2/2, terminating); " +
				"contour-envoy-ddd (phase Running, node node-3, Ready condition False, containers ready 2/2)",
		},
		{
			name:    "no matching pods",
			pods:    []*corev1.Pod{newPod("contour-aaa", map[string]string{"app.kubernetes.io/component": "contour"}, corev1.PodRunning, "node-1", true)},
			wantErr: "no pods exist for selector: app.kubernetes.io/component=envoy",
		},
		{
			name:    "list error",
			listErr: errors.New("list failed"),
			wantErr: "list failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := fake.NewClientset()
			for _, pod := range tc.pods {
				require.NoError(t, client.Tracker().Add(pod))
			}
			if tc.listErr != nil {
				client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tc.listErr
				})
			}

			pod, err := findReadyPod(t.Context(), client, namespace, selector)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Nil(t, pod)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.want, pod.Name)
		})
	}
}

func TestSkipKnownFailure(t *testing.T) {
	installed := func(mode string) func(*testing.T) {
		return func(t *testing.T) { SkipKnownFailureInMode(t, mode, "prerequisite") }
	}
	for _, tc := range []struct {
		name, envMode, runKnown string
		skip                    func(*testing.T)
		skipped                 bool
	}{
		{name: "installed enforce", skip: installed("enforce"), skipped: true},
		{name: "installed off with stale enforce expectation", envMode: "enforce", skip: installed("off")},
		{name: "installed enforce with opt-in", runKnown: "true", skip: installed("enforce")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(AuthzExpectedModeEnv, tc.envMode)
			t.Setenv(AuthzRunKnownFailuresEnv, tc.runKnown)
			ran := false
			t.Run("case", func(t *testing.T) {
				tc.skip(t)
				ran = true
			})
			require.Equal(t, !tc.skipped, ran)
		})
	}
}

func TestCheckDispatchedNotFound(t *testing.T) {
	const id = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/missing"
	parsed, err := resources.ParseResource(id)
	require.NoError(t, err)
	serve := func(handler http.HandlerFunc) []byte {
		recorder := httptest.NewRecorder()
		handler(recorder, httptest.NewRequest(http.MethodGet, id, nil))
		require.Equal(t, http.StatusNotFound, recorder.Code)
		return recorder.Body.Bytes()
	}

	dispatched := serve(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, armrest.NewNotFoundResponse(parsed).Apply(r.Context(), w, r))
	})
	require.NoError(t, CheckDispatchedNotFound(dispatched, strings.ToLower(id)))
	require.Error(t, CheckDispatchedNotFound(dispatched, id+"-other"))
	require.Error(t, CheckDispatchedNotFound(serve(validator.APINotFoundHandler()), id))
}
