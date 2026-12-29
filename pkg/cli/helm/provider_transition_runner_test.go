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

package helm

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// providerRunFixture is a completed radius CA lifecycle with five Helm-owned
// workloads at two replicas, and an observer that reports whichever provider the
// fake Helm apply last installed.
type providerRunFixture struct {
	w         *certificateExecutionWriter
	executor  *providerTransitionExecutor
	installed authz.TLSProvider
	applied   int
	observe   func(LoadedTrustObservation) LoadedTrustObservation
	// loaded returns the CAs the fake components report; the default is the internal CA.
	loaded func(context.Context) ([]string, error)
}

func newProviderRunFixture(t *testing.T) *providerRunFixture {
	t.Helper()
	w := completedLifecycleFixture(t)
	f := &providerRunFixture{w: w, installed: authz.TLSProviderRadius}
	internal := caFingerprint(t, w.state.Planes["internal"].NewCA)
	f.loaded = func(context.Context) ([]string, error) { return []string{internal}, nil }
	two := int32(2)
	for _, name := range providerTransitionWorkloads {
		_, err := w.store.kube.AppsV1().Deployments(w.store.namespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: w.store.namespace, UID: types.UID(name + "-uid"),
				Labels:      map[string]string{"app.kubernetes.io/managed-by": "Helm"},
				Annotations: map[string]string{helmReleaseNameAnnotation: w.store.release, helmReleaseNamespaceAnnotation: w.store.namespace}},
			Spec: appsv1.DeploymentSpec{Replicas: &two,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": name}}},
			Status: appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	f.executor = &providerTransitionExecutor{
		impl: &Impl{}, store: w.store, timeout: time.Second,
		apply: func(ctx context.Context, scaleUp func(context.Context) error) (int, error) {
			f.installed, f.applied = authz.TLSProviderExternal, f.applied+1
			return 2, scaleUp(ctx)
		},
		observeLoadedTrust: func(ctx context.Context, _ LoadedTrustTarget) (LoadedTrustObservation, error) {
			cas, err := f.loaded(ctx)
			if err != nil {
				return LoadedTrustObservation{}, err
			}
			observation := providerObservation(f.installed, authz.ModeEnforce, cas...)
			if f.observe != nil {
				observation = f.observe(observation)
			}
			return observation, nil
		},
	}
	return f
}

func (f *providerRunFixture) request() providerTransitionRequest {
	return providerTransitionRequest{Source: authz.TLSProviderRadius, Target: authz.TLSProviderExternal,
		Mode: authz.ModeEnforce, BaselineRevision: 1, ConfirmOutage: true}
}

func (f *providerRunFixture) journal(t *testing.T) providerTransitionState {
	t.Helper()
	journal, err := f.w.store.kube.CoreV1().ConfigMaps(f.w.store.namespace).Get(t.Context(), providerTransitionJournal, metav1.GetOptions{})
	require.NoError(t, err)
	var state providerTransitionState
	require.NoError(t, json.Unmarshal([]byte(journal.Data[providerTransitionKey]), &state))
	return state
}

func (f *providerRunFixture) replicas(t *testing.T) map[string]int32 {
	t.Helper()
	result := map[string]int32{}
	for _, name := range providerTransitionWorkloads {
		deployment, err := f.w.store.kube.AppsV1().Deployments(f.w.store.namespace).Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		result[name] = deploymentReplicas(deployment)
	}
	return result
}

// addPod leaves a pod behind, so the drain barrier cannot pass.
func (f *providerRunFixture) addPod(t *testing.T) {
	t.Helper()
	_, err := f.w.store.kube.CoreV1().Pods(f.w.store.namespace).Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ucp-0", Namespace: f.w.store.namespace, Labels: map[string]string{"app.kubernetes.io/name": "ucp"}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// stalled runs call, which must wait out a barrier, under a short deadline. The poll's
// first check is immediate, so the barrier is still evaluated before it times out.
func (f *providerRunFixture) stalled(t *testing.T, call func(context.Context) error) error {
	t.Helper()
	f.executor.timeout = 250 * time.Millisecond
	defer func() { f.executor.timeout = time.Second }()
	return call(t.Context())
}

func (f *providerRunFixture) runStalled(t *testing.T, request providerTransitionRequest) error {
	t.Helper()
	return f.stalled(t, func(ctx context.Context) error { return f.executor.run(ctx, request) })
}

func allReplicas(count int32) map[string]int32 {
	result := map[string]int32{}
	for _, name := range providerTransitionWorkloads {
		result[name] = count
	}
	return result
}

func TestProviderTransitionRunsRadiusToExternal(t *testing.T) {
	t.Parallel()
	f := newProviderRunFixture(t)
	require.NoError(t, f.executor.run(t.Context(), f.request()))

	state := f.journal(t)
	require.Equal(t, providerComplete, state.Phase)
	require.Equal(t, 2, state.AppliedRevision)
	require.NotNil(t, state.Plan.CARewrite)
	require.Equal(t, 1, f.applied)
	// The chart default is one replica; the recorded source count wins.
	require.Equal(t, allReplicas(2), f.replicas(t))
	snapshot, err := f.w.store.aggregationTransitionSnapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, rotationAggregationOnly, snapshot.Scope)

	// Rerunning a finished selection does not start another outage.
	require.ErrorContains(t, f.executor.run(t.Context(), providerTransitionRequest{Source: authz.TLSProviderExternal,
		Target: authz.TLSProviderExternal, Mode: authz.ModeEnforce, BaselineRevision: 2, ConfirmOutage: true}), "already installed")
}

func TestProviderTransitionInterruptedWhileStopping(t *testing.T) {
	t.Parallel()
	t.Run("rerun resumes", func(t *testing.T) {
		t.Parallel()
		f := newProviderRunFixture(t)
		f.addPod(t)
		require.ErrorContains(t, f.runStalled(t, f.request()), "ucp still has 1 pods")
		require.Equal(t, providerStopping, f.journal(t).Phase)
		require.Equal(t, allReplicas(0), f.replicas(t))
		require.Zero(t, f.applied)

		require.NoError(t, f.w.store.kube.CoreV1().Pods(f.w.store.namespace).Delete(t.Context(), "ucp-0", metav1.DeleteOptions{}))
		require.NoError(t, f.executor.run(t.Context(), f.request()))
		require.Equal(t, providerComplete, f.journal(t).Phase)
		require.Equal(t, allReplicas(2), f.replicas(t))
	})
	t.Run("recover restores the source", func(t *testing.T) {
		t.Parallel()
		f := newProviderRunFixture(t)
		f.addPod(t)
		require.Error(t, f.runStalled(t, f.request()))
		require.Equal(t, allReplicas(0), f.replicas(t))

		require.NoError(t, f.executor.recover(t.Context()))
		state := f.journal(t)
		require.Equal(t, providerReverted, state.Phase)
		require.Nil(t, state.Plan.CARewrite)
		require.Equal(t, allReplicas(2), f.replicas(t))
		require.Zero(t, f.applied)
		snapshot, err := f.w.store.aggregationTransitionSnapshot(t.Context())
		require.NoError(t, err)
		require.Equal(t, rotationComponentsAndAggregation, snapshot.Scope)
		require.NoError(t, f.executor.recover(t.Context()), "recovering a reverted transition is a no-op")

		// A reverted journal does not block a new transition.
		require.NoError(t, f.w.store.kube.CoreV1().Pods(f.w.store.namespace).Delete(t.Context(), "ucp-0", metav1.DeleteOptions{}))
		require.NoError(t, f.executor.run(t.Context(), f.request()))
		state = f.journal(t)
		require.Equal(t, providerComplete, state.Phase)
		require.NotEmpty(t, state.Plan.PreviousJournalUID+types.UID(state.Plan.PreviousJournalVersion))
	})
	t.Run("recover waits for the source provider", func(t *testing.T) {
		t.Parallel()
		f := newProviderRunFixture(t)
		f.addPod(t)
		require.Error(t, f.runStalled(t, f.request()))
		f.observe = withoutEngineProducer
		err := f.stalled(t, f.executor.recover)
		require.ErrorIs(t, err, errLoadedTrustEngineProducer)
		require.Equal(t, providerRecovering, f.journal(t).Phase, "a missing report is never success")
		require.ErrorContains(t, f.executor.run(t.Context(), f.request()), "recovery is unfinished")
		f.observe = nil
		require.NoError(t, f.executor.recover(t.Context()))
		require.Equal(t, providerReverted, f.journal(t).Phase)
	})
}

func TestProviderTransitionPointOfNoReturn(t *testing.T) {
	t.Parallel()
	f := newProviderRunFixture(t)
	f.executor.kubeContext = "test-context"
	f.executor.apply = func(context.Context, func(context.Context) error) (int, error) { return 0, errors.New("helm failed") }
	requireManualRecovery := func(err error, cause string) {
		t.Helper()
		for _, step := range []string{
			"TLS provider transition to external is past its point of no return",
			"stay scaled to zero until it finishes and --recover-tls-provider-transition cannot revert it",
			"Lease radius-system/radius-identity-operation or a pending Helm revision",
			"never roll the release back to the other provider",
			"run rad upgrade kubernetes --tls-provider external --confirm-tls-provider-outage --kubecontext \"test-context\" with the same chart and settings (mode enforce)",
			"resumes from ConfigMap radius-system/radius-provider-transition",
			"restores the recorded replica counts",
			"Do not scale the workloads up by hand: " + cause,
		} {
			require.ErrorContains(t, err, step)
		}
	}
	requireManualRecovery(f.executor.run(t.Context(), f.request()), "helm failed")
	state := f.journal(t)
	require.Equal(t, providerApplying, state.Phase)
	require.Equal(t, allReplicas(0), f.replicas(t))
	requireManualRecovery(f.executor.recover(t.Context()), "--recover-tls-provider-transition cannot revert a transition in applying")

	// A verifying transition is also finished forward, and a different target cannot take over.
	f.executor.apply = func(context.Context, func(context.Context) error) (int, error) {
		f.installed = authz.TLSProviderExternal
		return 2, nil
	}
	f.observe = withoutEngineProducer
	err := f.runStalled(t, f.request())
	require.ErrorIs(t, err, errLoadedTrustEngineProducer)
	require.Equal(t, providerVerifying, f.journal(t).Phase)
	require.ErrorContains(t, f.executor.recover(t.Context()), "point of no return")
	other := f.request()
	other.Mode = authz.ModeDryRun
	require.ErrorContains(t, f.executor.run(t.Context(), other), "unfinished TLS provider transition targets external in enforce mode")

	f.observe = nil
	require.NoError(t, f.executor.run(t.Context(), f.request()))
	require.Equal(t, providerComplete, f.journal(t).Phase)
	require.Equal(t, allReplicas(2), f.replicas(t))
}

func TestProviderTransitionBlocksBeforeMutation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		edit   func(*testing.T, *providerRunFixture, *providerTransitionRequest)
		want   string
		engine bool
	}{
		{name: "missing engine report", engine: true, want: "blocked before mutation",
			edit: func(_ *testing.T, f *providerRunFixture, _ *providerTransitionRequest) {
				f.observe = withoutEngineProducer
			}},
		{name: "external to radius requires selfSigned", want: "radius-project/radius#14047",
			edit: func(_ *testing.T, f *providerRunFixture, r *providerTransitionRequest) {
				r.Source, r.Target, r.CertificateMode = authz.TLSProviderExternal, authz.TLSProviderRadius, "caSecret"
			}},
		{name: "no outage consent", want: "--yes does not imply it",
			edit: func(_ *testing.T, _ *providerRunFixture, r *providerTransitionRequest) { r.ConfirmOutage = false }},
		{name: "off is not a bridge", want: "Off is not a transition bridge",
			edit: func(_ *testing.T, _ *providerRunFixture, r *providerTransitionRequest) { r.Mode = authz.ModeOff }},
		{name: "scaled-down workload", want: "controller Deployment is scaled to zero",
			edit: func(t *testing.T, f *providerRunFixture, _ *providerTransitionRequest) {
				deployment, err := f.w.store.kube.AppsV1().Deployments(f.w.store.namespace).Get(t.Context(), "controller", metav1.GetOptions{})
				require.NoError(t, err)
				zero := int32(0)
				deployment.Spec.Replicas = &zero
				_, err = f.w.store.kube.AppsV1().Deployments(f.w.store.namespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
				require.NoError(t, err)
			}},
		{name: "foreign workload", want: "not owned by Helm release",
			edit: func(t *testing.T, f *providerRunFixture, _ *providerTransitionRequest) {
				deployment, err := f.w.store.kube.AppsV1().Deployments(f.w.store.namespace).Get(t.Context(), "bicep-de", metav1.GetOptions{})
				require.NoError(t, err)
				delete(deployment.Labels, "app.kubernetes.io/managed-by")
				_, err = f.w.store.kube.AppsV1().Deployments(f.w.store.namespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
				require.NoError(t, err)
			}},
		{name: "incomplete CA lifecycle", want: "cannot pin aggregation trust",
			edit: func(t *testing.T, f *providerRunFixture, _ *providerTransitionRequest) {
				f.w.state.Phase = rotationRetire
				f.w.state.Execution.FinalReleaseVersion = 0
				data, err := json.Marshal(f.w.state)
				require.NoError(t, err)
				journal, err := f.w.store.kube.CoreV1().ConfigMaps(f.w.store.namespace).Get(t.Context(), rotationJournalName, metav1.GetOptions{})
				require.NoError(t, err)
				journal.Data[rotationJournalKey] = string(data)
				_, err = f.w.store.kube.CoreV1().ConfigMaps(f.w.store.namespace).Update(t.Context(), journal, metav1.UpdateOptions{})
				require.NoError(t, err)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newProviderRunFixture(t)
			request := f.request()
			tt.edit(t, f, &request)
			kube := f.w.store.kube.(*kubefake.Clientset)
			kube.ClearActions()
			require.ErrorContains(t, f.executor.preflight(t.Context(), request), tt.want, "preflight refuses what run refuses")
			requireOnlyReads(t, kube, "preflight")
			err := f.executor.run(t.Context(), request)
			require.ErrorContains(t, err, tt.want)
			require.Equal(t, tt.engine, errors.Is(err, errLoadedTrustEngineProducer))
			_, err = f.w.store.kube.CoreV1().ConfigMaps(f.w.store.namespace).Get(t.Context(), providerTransitionJournal, metav1.GetOptions{})
			require.Error(t, err, "nothing is recorded before the source barrier and workload checks pass")
			require.Zero(t, f.applied)
		})
	}
}

// TestProviderTransitionPreflightAdmitsLikeRun proves --preflight-only admits a new or
// resumable transition, and refuses an unfinished one exactly as run would, read-only.
func TestProviderTransitionPreflightAdmitsLikeRun(t *testing.T) {
	t.Parallel()
	f := newProviderRunFixture(t)
	kube := f.w.store.kube.(*kubefake.Clientset)
	preflight := func(request providerTransitionRequest) error {
		kube.ClearActions()
		defer requireOnlyReads(t, kube, "preflight")
		return f.executor.preflight(t.Context(), request)
	}
	require.NoError(t, preflight(f.request()))
	_, err := kube.CoreV1().ConfigMaps(f.w.store.namespace).Get(t.Context(), providerTransitionJournal, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))

	f.addPod(t)
	require.Error(t, f.runStalled(t, f.request()))
	require.Equal(t, providerStopping, f.journal(t).Phase)
	require.NoError(t, preflight(f.request()), "an unfinished transition resumes with the same selection")
	other := f.request()
	other.Mode = authz.ModeDryRun
	require.ErrorContains(t, preflight(other), "an unfinished TLS provider transition targets external in enforce mode")

	f.observe = withoutEngineProducer
	require.Error(t, f.stalled(t, f.executor.recover))
	require.Equal(t, providerRecovering, f.journal(t).Phase)
	require.ErrorContains(t, preflight(f.request()), "recovery is unfinished")
	f.observe = nil
	require.NoError(t, f.executor.recover(t.Context()))
	require.Equal(t, providerReverted, f.journal(t).Phase)
	unchanged := f.request()
	unchanged.Target = unchanged.Source
	require.ErrorContains(t, preflight(unchanged), "the selected TLS provider is already installed")
}

func TestProviderTransitionToExternalRefusesInitialInternalRoot(t *testing.T) {
	t.Parallel()
	b, _ := initialControllerFixture(t, "selfSigned", "radius")
	require.NoError(t, b.run(t.Context()))
	// The external chart drops Certificate radius-ca, which the completed journal still pins.
	removed := &initialCertificateInstaller{store: b.store, state: b.state, journal: b.journal}
	certificate, err := b.store.dynamic.Resource(rotationCertificateResource).Namespace(b.store.namespace).Get(t.Context(), "radius-ca", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, b.store.dynamic.Resource(rotationCertificateResource).Namespace(b.store.namespace).Delete(t.Context(), "radius-ca", metav1.DeleteOptions{}))
	require.True(t, apierrors.IsNotFound(removed.checkObservedMaterial(t.Context())))
	certificate.SetResourceVersion("")
	_, err = b.store.dynamic.Resource(rotationCertificateResource).Namespace(b.store.namespace).Create(t.Context(), certificate, metav1.CreateOptions{})
	require.NoError(t, err)

	executor := &providerTransitionExecutor{impl: &Impl{}, store: b.store, timeout: time.Second}
	_, err = executor.begin(t.Context(), providerTransitionRequest{Source: authz.TLSProviderRadius, Target: authz.TLSProviderExternal,
		Mode: authz.ModeEnforce, BaselineRevision: 1, ConfirmOutage: true})
	require.ErrorContains(t, err, "blocked before mutation: the initial certificate journal pins Certificate radius-ca")
	_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), providerTransitionJournal, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}
