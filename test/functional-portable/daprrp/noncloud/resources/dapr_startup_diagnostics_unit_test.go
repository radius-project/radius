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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func daprConsumerTestPod() *corev1.Pod {
	started := metav1.NewTime(time.Date(2026, 12, 16, 16, 54, 0, 0, time.UTC))
	finished := metav1.NewTime(started.Add(5 * time.Second))
	isStarted := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "consumer", Namespace: "test",
			Labels: map[string]string{"radapp.io/application": "test-app"},
			Annotations: map[string]string{
				"dapr.io/app-id":  "consumer",
				"other/secretish": "must-not-appear",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "app",
					Ports: []corev1.ContainerPort{{Name: "web", ContainerPort: 3000, Protocol: corev1.ProtocolTCP}},
					Env:   []corev1.EnvVar{{Name: "PASSWORD", Value: "env-value-must-not-appear"}},
				},
				{
					Name: "daprd",
					Args: []string{"--arg-must-not-appear"},
					Ports: []corev1.ContainerPort{
						{Name: "dapr-grpc", ContainerPort: 50001, Protocol: corev1.ProtocolTCP},
						{Name: "dapr-internal", ContainerPort: 50002, Protocol: corev1.ProtocolTCP},
						{Name: "dup", ContainerPort: 3000, Protocol: corev1.ProtocolTCP},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Started: &isStarted, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}}},
				{
					Name: "daprd", RestartCount: 1, Started: &isStarted,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: finished}},
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1, Reason: "Error", StartedAt: started, FinishedAt: finished,
					}},
				},
			},
		},
	}
}

func TestCollectDaprStartupDiagnostics(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 16, 16, 54, 0, 0, time.UTC)
	other := daprConsumerTestPod()
	other.Name = "other-app"
	other.Labels = map[string]string{"radapp.io/application": "other"}
	client := fake.NewClientset(
		daprConsumerTestPod(),
		other,
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "later", Namespace: "test"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "consumer"},
			Type:           corev1.EventTypeWarning, Reason: "BackOff", Count: 2,
			LastTimestamp: metav1.NewTime(base.Add(time.Minute)),
		},
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "earlier", Namespace: "test"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "consumer"},
			Type:           corev1.EventTypeNormal, Reason: "Started",
			LastTimestamp: metav1.NewTime(base),
		},
	)

	var lines []string
	collectDaprStartupDiagnostics(t.Context(), client, "test", "test-app", func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	output := strings.Join(lines, "\n")

	require.Contains(t, output, "Pod consumer: phase=Running")
	require.NotContains(t, output, "Pod other-app")
	require.Contains(t, output, `annotation dapr.io/app-id="consumer"`)
	require.Contains(t, output, "container daprd declared ports=[dapr-grpc:50001/TCP,dapr-internal:50002/TCP,dup:3000/TCP]")
	require.Contains(t, output, "WARNING: port 3000/TCP declared by app,daprd")
	require.Contains(t, output, `container daprd status: ready=false started=true restarts=1 state=running(startedAt=2026-12-16T16:54:05Z) lastState=terminated(exitCode=1 reason="Error" startedAt=2026-12-16T16:54:00Z finishedAt=2026-12-16T16:54:05Z`)
	require.Contains(t, output, "previous logs of container daprd")
	require.Contains(t, output, "current logs of container daprd")
	require.NotContains(t, output, "logs of container app", "containers without restarts are covered by the log streamer")
	for _, secret := range []string{"must-not-appear", "PASSWORD"} {
		require.NotContains(t, output, secret)
	}

	started := strings.Index(output, "Event Normal Started Pod/consumer count=1")
	backOff := strings.Index(output, "Event Warning BackOff Pod/consumer count=2")
	require.NotEqual(t, -1, started)
	require.NotEqual(t, -1, backOff)
	require.Less(t, started, backOff, "events must be in time order")
}

func TestCollectDaprStartupDiagnosticsEventSeries(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 16, 16, 54, 0, 0, time.UTC)
	events := make([]corev1.Event, diagnosticsMaxEvents+1)
	for i := range events {
		events[i] = corev1.Event{
			Type:      corev1.EventTypeNormal,
			Reason:    "Scheduled",
			EventTime: metav1.NewMicroTime(base),
		}
	}
	events[0] = corev1.Event{
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "consumer"},
		Type:           corev1.EventTypeWarning, Reason: "BackOff", Count: 2,
		LastTimestamp: metav1.NewTime(base.Add(-time.Minute)),
		Series: &corev1.EventSeries{
			Count:            4,
			LastObservedTime: metav1.NewMicroTime(base.Add(time.Minute)),
		},
	}

	var lines []string
	logEvents(events, func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})

	require.Len(t, lines, diagnosticsMaxEvents+1)
	require.Contains(t, lines[len(lines)-1], "Event Warning BackOff Pod/consumer count=4")
	require.Contains(t, lines[len(lines)-1], "last=2026-12-16T16:55:00Z")
}

func TestCollectDaprStartupDiagnosticsListErrors(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset()
	client.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})

	var lines []string
	collectDaprStartupDiagnostics(t.Context(), client, "test", "test-app", func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	output := strings.Join(lines, "\n")

	require.Contains(t, output, "failed to list pods: API unavailable")
	require.Contains(t, output, "failed to list events: API unavailable")
}
