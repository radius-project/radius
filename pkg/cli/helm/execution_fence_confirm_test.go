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

package helm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	"github.com/radius-project/radius/pkg/authz/execution"
)

const testFenceToken = "0f8e2a64-6a51-4c8e-9a1b-2f7d3c5e9b10"

func ucpRollout(oldPod bool) []any {
	labels := map[string]string{"app.kubernetes.io/name": "ucp"}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ucp", Namespace: "radius-system", UID: "dep", Generation: 2, Annotations: map[string]string{deploymentRevisionAnnotation: "2"}},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: labels}},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	owner := func(kind, name string, uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: kind, Name: name, UID: uid, Controller: ptr.To(true)}}
	}
	replicaSet := func(name, revision string) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "radius-system", UID: types.UID(name), Labels: labels,
			Annotations: map[string]string{deploymentRevisionAnnotation: revision}, OwnerReferences: owner("Deployment", "ucp", "dep")}}
	}
	pod := func(name, rs string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "radius-system", Labels: labels, OwnerReferences: owner("ReplicaSet", rs, types.UID(rs))}}
	}
	objects := []any{deployment, replicaSet("ucp-old", "1"), replicaSet("ucp-new", "2"), pod("ucp-new-a", "ucp-new")}
	if oldPod {
		objects = append(objects, pod("ucp-old-a", "ucp-old"))
	}
	return objects
}

func Test_confirmExecutionModeFence(t *testing.T) {
	enforce := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}
	withToken := func(values map[string]any, token string) map[string]any {
		values = copyValues(values)
		setNestedValue(values, token, "ucp", "executionModeFence", "confirmNonEnforceStopped")
		return values
	}
	nonEnforce := &execution.ModeFence{Mode: execution.FenceNonEnforce, NonEnforceToken: testFenceToken}

	tests := []struct {
		name        string
		config      map[string]any
		explicit    map[string]any
		fence       *execution.ModeFence
		oldPod      bool
		wantRead    bool
		wantReapply bool
		wantErr     string
	}{
		{name: "confirms a non-enforce latch", config: enforce, explicit: enforce, fence: nonEnforce, wantRead: true, wantReapply: true},
		{name: "explicit value wins", config: withToken(enforce, "user"), explicit: withToken(enforce, "user"), fence: nonEnforce},
		{name: "off mode", config: map[string]any{}, fence: nonEnforce},
		{name: "dry run mode", config: map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}, fence: nonEnforce},
		{name: "postgresql store", config: map[string]any{"global": enforce["global"], "database": map[string]any{"enabled": true}}, fence: nonEnforce},
		{name: "no fence", config: enforce, wantRead: true},
		{name: "fence already enforces", config: enforce, fence: &execution.ModeFence{Mode: execution.FenceEnforce}, wantRead: true},
		{name: "stored value already confirms the latch", config: withToken(enforce, testFenceToken), fence: nonEnforce, wantRead: true},
		{name: "stale stored value", config: withToken(enforce, "old"), fence: nonEnforce, wantRead: true, wantReapply: true},
		{name: "old UCP pod remains", config: enforce, fence: nonEnforce, oldPod: true, wantErr: "belongs to an earlier rollout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs []string
			read := false
			client := fake.NewClientset()
			for _, obj := range ucpRollout(tt.oldPod) {
				switch o := obj.(type) {
				case *appsv1.Deployment:
					_, _ = client.AppsV1().Deployments(o.Namespace).Create(t.Context(), o, metav1.CreateOptions{})
				case *appsv1.ReplicaSet:
					_, _ = client.AppsV1().ReplicaSets(o.Namespace).Create(t.Context(), o, metav1.CreateOptions{})
				case *corev1.Pod:
					_, _ = client.CoreV1().Pods(o.Namespace).Create(t.Context(), o, metav1.CreateOptions{})
				}
			}
			impl := &Impl{
				logger:                     func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) },
				newUCPAPIServerTrustClient: func(string) (kubernetes.Interface, error) { return client, nil },
				readExecutionModeFence: func(context.Context, string) (*execution.ModeFence, error) {
					read = true
					return tt.fence, nil
				},
				fenceConfirmTimeout: 50 * time.Millisecond,
				fenceConfirmPoll:    10 * time.Millisecond,
			}
			rel := &releasev1.Release{Chart: &chart.Chart{Values: map[string]any{}}, Config: tt.config}

			var reapplied map[string]any
			err := impl.confirmExecutionModeFence(t.Context(), "kind", "radius-system", rel, tt.explicit, func(_ context.Context, values map[string]any) error {
				reapplied = values
				return nil
			})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.NotContains(t, err.Error(), testFenceToken)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantRead, read)
			if tt.wantReapply {
				explicit := tt.explicit
				if explicit == nil {
					explicit = map[string]any{}
				}
				require.Equal(t, withToken(explicit, testFenceToken), reapplied)
			} else {
				require.Nil(t, reapplied)
			}
			for _, line := range logs {
				require.False(t, strings.Contains(line, testFenceToken), "the token must not be logged")
			}
		})
	}
}
