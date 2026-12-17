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
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/radius-project/radius/test/rp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
)

const (
	diagnosticsTimeout     = 30 * time.Second
	diagnosticsLogTail     = int64(100)
	diagnosticsLogMaxBytes = int64(32 * 1024)
	diagnosticsMaxEvents   = 100
)

// logDaprStartupDiagnostics records the pod state that the shared log streamer
// does not keep: container restarts and their earlier output, pod events, and
// declared ports. Teardown deletes the namespace, so this must run before it.
// Environment variables and container arguments are not recorded.
func logDaprStartupDiagnostics(namespace, application string) func(context.Context, *testing.T, rp.RPTest) {
	return func(ctx context.Context, t *testing.T, ct rp.RPTest) {
		t.Helper()
		// The step context can already be canceled when a test times out.
		diagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), diagnosticsTimeout)
		defer cancel()
		collectDaprStartupDiagnostics(diagCtx, ct.Options.K8sClient, namespace, application, t.Logf)
	}
}

func collectDaprStartupDiagnostics(ctx context.Context, client kubernetes.Interface, namespace, application string, logf func(string, ...any)) {
	logf("Dapr startup diagnostics for application %s in namespace %s", application, namespace)

	selector := labels.Set{"radapp.io/application": application}.AsSelector().String()
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		logf("failed to list pods: %v", err)
	} else {
		if len(pods.Items) == 0 {
			logf("no pods match %s", selector)
		}
		for i := range pods.Items {
			logPodDiagnostics(ctx, client, &pods.Items[i], logf)
		}
	}

	events, err := client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		logf("failed to list events: %v", err)
		return
	}
	logEvents(events.Items, logf)
}

func logPodDiagnostics(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod, logf func(string, ...any)) {
	logf("Pod %s: phase=%s created=%s started=%s deleted=%s node=%s podIP=%s hostNetwork=%t",
		pod.Name, pod.Status.Phase, formatTime(&pod.CreationTimestamp), formatTime(pod.Status.StartTime),
		formatTime(pod.DeletionTimestamp), pod.Spec.NodeName, pod.Status.PodIP, pod.Spec.HostNetwork)

	for _, condition := range pod.Status.Conditions {
		logf("  condition %s=%s at %s reason=%q message=%q",
			condition.Type, condition.Status, formatTime(&condition.LastTransitionTime), condition.Reason, condition.Message)
	}

	annotationKeys := make([]string, 0, len(pod.Annotations))
	for key := range pod.Annotations {
		if strings.HasPrefix(key, "dapr.io/") {
			annotationKeys = append(annotationKeys, key)
		}
	}
	sort.Strings(annotationKeys)
	for _, key := range annotationKeys {
		logf("  annotation %s=%q", key, pod.Annotations[key])
	}

	// Containers in a pod share one network namespace, so a port declared by
	// two of them is a candidate for a bind conflict.
	portOwners := map[string][]string{}
	specs := append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...)
	for _, container := range specs {
		ports := make([]string, 0, len(container.Ports))
		for _, port := range container.Ports {
			key := fmt.Sprintf("%d/%s", port.ContainerPort, port.Protocol)
			portOwners[key] = append(portOwners[key], container.Name)
			description := fmt.Sprintf("%s:%s", port.Name, key)
			if port.HostPort != 0 {
				description += fmt.Sprintf("(hostPort %d)", port.HostPort)
			}
			ports = append(ports, description)
		}
		logf("  container %s declared ports=[%s]", container.Name, strings.Join(ports, ","))
	}
	sharedPorts := make([]string, 0)
	for port, owners := range portOwners {
		if len(owners) > 1 {
			sharedPorts = append(sharedPorts, fmt.Sprintf("%s declared by %s", port, strings.Join(owners, ",")))
		}
	}
	sort.Strings(sharedPorts)
	for _, shared := range sharedPorts {
		logf("  WARNING: port %s", shared)
	}

	statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, status := range statuses {
		started := "unknown"
		if status.Started != nil {
			started = fmt.Sprintf("%t", *status.Started)
		}
		logf("  container %s status: ready=%t started=%s restarts=%d state=%s lastState=%s",
			status.Name, status.Ready, started, status.RestartCount,
			formatContainerState(status.State), formatContainerState(status.LastTerminationState))

		// The shared streamer follows only the first instance of each container.
		// Record both instances when the container has restarted.
		if status.RestartCount > 0 {
			logContainerLogTail(ctx, client, pod, status.Name, true, logf)
			logContainerLogTail(ctx, client, pod, status.Name, false, logf)
		}
	}
}

func logContainerLogTail(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod, container string, previous bool, logf func(string, ...any)) {
	instance := "current"
	if previous {
		instance = "previous"
	}
	tail, limit := diagnosticsLogTail, diagnosticsLogMaxBytes
	stream, err := client.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container:  container,
		Previous:   previous,
		Timestamps: true,
		TailLines:  &tail,
		LimitBytes: &limit,
	}).Stream(ctx)
	if err != nil {
		logf("  failed to read %s logs of container %s: %v", instance, container, err)
		return
	}
	defer stream.Close()

	contents, err := io.ReadAll(io.LimitReader(stream, limit))
	if err != nil {
		logf("  failed to read %s logs of container %s: %v", instance, container, err)
	}
	logf("  last %d lines of %s logs of container %s:\n%s", tail, instance, container, strings.TrimRight(string(contents), "\n"))
}

func logEvents(events []corev1.Event, logf func(string, ...any)) {
	sort.SliceStable(events, func(i, j int) bool {
		return eventTime(events[i]).Before(eventTime(events[j]))
	})
	if len(events) > diagnosticsMaxEvents {
		logf("showing the last %d of %d events", diagnosticsMaxEvents, len(events))
		events = events[len(events)-diagnosticsMaxEvents:]
	}
	for _, event := range events {
		count := max(event.Count, 1)
		if event.Series != nil && event.Series.Count > 0 {
			count = event.Series.Count
		}
		logf("Event %s %s %s/%s count=%d first=%s last=%s: %s",
			event.Type, event.Reason, event.InvolvedObject.Kind, event.InvolvedObject.Name, count,
			formatTime(&event.FirstTimestamp), eventTime(event).UTC().Format(time.RFC3339Nano), event.Message)
	}
}

func eventTime(event corev1.Event) time.Time {
	switch {
	case event.Series != nil && !event.Series.LastObservedTime.IsZero():
		return event.Series.LastObservedTime.Time
	case !event.LastTimestamp.IsZero():
		return event.LastTimestamp.Time
	case !event.EventTime.IsZero():
		return event.EventTime.Time
	default:
		return event.CreationTimestamp.Time
	}
}

func formatContainerState(state corev1.ContainerState) string {
	switch {
	case state.Waiting != nil:
		return fmt.Sprintf("waiting(reason=%q message=%q)", state.Waiting.Reason, state.Waiting.Message)
	case state.Running != nil:
		return fmt.Sprintf("running(startedAt=%s)", formatTime(&state.Running.StartedAt))
	case state.Terminated != nil:
		return fmt.Sprintf("terminated(exitCode=%d reason=%q startedAt=%s finishedAt=%s message=%q)",
			state.Terminated.ExitCode, state.Terminated.Reason, formatTime(&state.Terminated.StartedAt),
			formatTime(&state.Terminated.FinishedAt), state.Terminated.Message)
	default:
		return "none"
	}
}

func formatTime(value *metav1.Time) string {
	if value == nil || value.IsZero() {
		return "-"
	}
	return value.UTC().Format(time.RFC3339Nano)
}
