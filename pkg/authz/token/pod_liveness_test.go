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

package token

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
)

const testPodName = "ucp-7d9c-abcde"

// fakePods is a PodLookup with fixed results.
type fakePods struct {
	pod    PodState
	exists bool
	err    error
}

func (f *fakePods) Pod(_ context.Context, namespace, name string) (PodState, bool, error) {
	if namespace != testNamespace || name != testPodName {
		return PodState{}, false, nil
	}
	return f.pod, f.exists, f.err
}

func TestVerify_PodLiveness(t *testing.T) {
	t.Parallel()
	bound := podBoundClaims("ucp", map[string]any{"name": testPodName, "uid": testPodUID})
	deletedAt := func(ago time.Duration) PodState {
		return PodState{UID: testPodUID, DeletionTime: start.Add(-ago)}
	}

	tests := []struct {
		name   string
		pods   fakePods
		claims jwt.MapClaims
		code   string
	}{
		{name: "running pod", pods: fakePods{pod: PodState{UID: testPodUID}, exists: true}, claims: bound},
		{name: "terminating within leeway", pods: fakePods{pod: deletedAt(30 * time.Second), exists: true}, claims: bound},
		{name: "terminating past leeway", pods: fakePods{pod: deletedAt(2 * time.Minute), exists: true}, claims: bound, code: v1.CodeInvalidAuthenticationInfo},
		{name: "pod gone", pods: fakePods{}, claims: bound, code: v1.CodeInvalidAuthenticationInfo},
		{name: "pod replaced", pods: fakePods{pod: PodState{UID: "0a0b0c0d-1111-2222-3333-444455556666"}, exists: true}, claims: bound, code: v1.CodeInvalidAuthenticationInfo},
		{name: "lookup failed", pods: fakePods{err: errors.New("boom")}, claims: bound, code: v1.CodeAuthorizationUnavailable},
		{name: "token not pod-bound", pods: fakePods{pod: PodState{UID: testPodUID}, exists: true}, claims: podBoundClaims("ucp", nil), code: v1.CodeInvalidAuthenticationInfo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pods := tt.pods
			v, err := New(Config{Namespace: testNamespace, Audience: testAudience, Keys: newFakeSource(defaultKeys()), Now: (&fakeClock{now: start}).Now, Pods: &pods})
			require.NoError(t, err)
			require.NoError(t, v.Refresh(t.Context()))
			tok := sign(t, jwt.SigningMethodES256, "ec", ecKey, tt.claims)

			_, verifyErr := v.Verify(t.Context(), tok)
			_, _, boundErr := v.VerifyPodBound(t.Context(), tok)
			if tt.code == "" {
				require.NoError(t, verifyErr)
				require.NoError(t, boundErr)
				return
			}
			requireCode(t, verifyErr, tt.code)
			requireCode(t, boundErr, tt.code)
		})
	}
}

func testPod(uid string, deleting bool) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNamespace, UID: types.UID(uid)}}
	if deleting {
		pod.DeletionTimestamp = &metav1.Time{Time: start}
	}
	return pod
}

func TestPodInformer(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset(testPod(testPodUID, true))
	pods := NewPodInformer(client, testNamespace)
	go pods.Run(t.Context())

	pod, exists, err := pods.Pod(t.Context(), testNamespace, testPodName)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, PodState{UID: testPodUID, DeletionTime: start}, pod)

	require.NoError(t, client.CoreV1().Pods(testNamespace).Delete(t.Context(), testPodName, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, exists, err := pods.Pod(t.Context(), testNamespace, testPodName)
		return err == nil && !exists
	}, 5*time.Second, 10*time.Millisecond)

	_, _, err = pods.Pod(t.Context(), "other", testPodName)
	require.Error(t, err)
}

func TestPodInformer_ReadsThroughOnCacheMiss(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset(testPod(testPodUID, false))
	// The informer sees no pods, as if its cache is behind the API server.
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.PodList{}, nil
	})
	client.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, watch.NewFake(), nil
	})
	pods := NewPodInformer(client, testNamespace)
	go pods.Run(t.Context())

	pod, exists, err := pods.Pod(t.Context(), testNamespace, testPodName)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, testPodUID, pod.UID)

	_, exists, err = pods.Pod(t.Context(), testNamespace, "missing")
	require.NoError(t, err)
	require.False(t, exists)
}

func TestPodInformer_NotSynced(t *testing.T) {
	t.Parallel()
	pods := NewPodInformer(fake.NewClientset(), testNamespace)
	pods.syncTimeout = 50 * time.Millisecond

	_, _, err := pods.Pod(t.Context(), testNamespace, testPodName)
	require.Error(t, err)
}
