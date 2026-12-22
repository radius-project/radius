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
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/test/k8sutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func pinInjectorFixture(t *testing.T, w *certificateExecutionWriter) {
	t.Helper()
	deployment, replicaSet, pod := injectorFixture("cert-manager-cainjector")
	for _, object := range []runtime.Object{deployment, replicaSet, pod} {
		require.NoError(t, w.store.kube.(*kubefake.Clientset).Tracker().Add(object))
	}

	instances, err := inspectCAInjectorPrerequisites(t.Context(), w.store.kube, w.store.namespace)
	require.NoError(t, err)
	w.state.Execution.CAInjectorSHA256, err = bootstrapDigest(instances)
	require.NoError(t, err)
}

func TestCertificateSelectedPhaseRendering(t *testing.T) {
	w := lifecycleExecutionFixture(t)
	selected, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	values := map[string]any{"global": map[string]any{"rbac": map[string]any{
		"enabled": true, "tls": map[string]any{"provider": "radius"},
		"certificates": map[string]any{"mode": "selfSigned"},
	}}}
	settings, err := resolveAuthzMode(selected.Values, nil, values)
	require.NoError(t, err)
	target, err := certificateProfilePlan(selected, resolveEffectiveChartValues(selected.Values, nil, values), w.store.namespace, settings)
	require.NoError(t, err)
	w.state.Execution.ChartSHA256, err = bootstrapDigest(selected)
	require.NoError(t, err)
	w.state.Execution.BaselineValuesSHA256, err = bootstrapDigest(values)
	require.NoError(t, err)
	w.state.Execution.TargetValuesSHA256, err = bootstrapDigest(target.Values)
	require.NoError(t, err)
	w.state.Execution.ServingSecret = "radius-aggregation-" + w.state.ID
	w.state.Execution.PreviousServingSecret = "ucp-apiserver-tls"
	options := NewDefaultClusterOptions()
	options.RadiusInstalled, options.RadiusReleaseValues = true, copyValues(values)
	history := []*releasev1.Release{{Name: w.store.release, Namespace: w.store.namespace, Version: 1,
		Chart: selected, Config: copyValues(values), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}}
	impl := &Impl{contourCluster: &fakeContourCluster{capabilities: capabilitiesWith()}}
	// This uses the real selected templates and in-memory Helm history. It is
	// not controller issuance, dry-run API admission, or authenticated evidence.
	w.observeLoaded = func(ctx context.Context, _ certificateLifecycle) error { return ctx.Err() }
	require.NoError(t, withIdentityOperation(t.Context(), w.store.kube, w.store.namespace, func(operation *identityOperation) error {
		w.operation = operation
		require.NoError(t, w.save(t.Context(), w.state))
		for _, name := range []string{"internal", "aggregation"} {
			require.NoError(t, w.publishSource(t.Context(), name, w.state.ID+"/publish"))
		}
		convergeAPIServiceFixture(t, w)
		executor := &certificateLifecycleExecutor{writer: w}
		require.NoError(t, executor.advance(t.Context(), rotationPublish))
		for _, phase := range []rotationPhase{rotationAdopt, rotationIssue} {
			require.NoError(t, executor.advance(t.Context(), phase))
			objects, err := w.renderSelectedPhase(t.Context(), impl, options, selected, target, history, "")
			require.NoError(t, err)
			foundLeaf, foundUCP := false, false
			for _, object := range objects {
				if object.GetKind() == "Certificate" {
					foundLeaf = true
					name, _, err := unstructured.NestedString(object.Object, "spec", "secretName")
					require.NoError(t, err)
					require.Equal(t, w.state.Execution.ServingSecret, name)
					issuer, _, err := unstructured.NestedString(object.Object, "spec", "issuerRef", "name")
					require.NoError(t, err)
					require.Equal(t, w.state.Planes["aggregation"].Issuer.Name, issuer)
				} else if object.GetName() == "ucp" {
					foundUCP = true
					nonce, _, err := unstructured.NestedString(object.Object, "spec", "template", "metadata", "annotations", certificateExecutionOwner)
					require.NoError(t, err)
					if phase == rotationIssue {
						require.Equal(t, w.state.ID+"/issue", nonce)
					} else {
						require.Empty(t, nonce)
					}
				}
			}
			require.Equal(t, phase == rotationIssue, foundLeaf)
			require.True(t, foundUCP)
			hash, err := bootstrapDigest(selected)
			require.NoError(t, err)
			require.Equal(t, w.state.Execution.ChartSHA256, hash, "render projection must not mutate the chart persisted in Helm history")
		}
		return nil
	}))
}
func TestCertificateLifecyclePhaseExecutorFixtures(t *testing.T) {
	for _, scenario := range []string{"complete", "observer unavailable", "interrupted final reconciliation"} {
		t.Run(scenario, func(t *testing.T) {
			w := lifecycleExecutionFixture(t)
			pinInjectorFixture(t, w)
			target := &certificateTarget{Mode: w.state.Mode, Provider: w.state.Provider, Values: map[string]any{}}
			var err error
			w.state.Execution.TargetValuesSHA256, err = bootstrapDigest(target.Values)
			require.NoError(t, err)
			executor := &certificateLifecycleExecutor{writer: w, target: target, options: NewDefaultClusterOptions()}
			executor.options.Radius.Timeout = 2 * time.Second
			kube := w.store.kube.(*kubefake.Clientset)
			if scenario == "observer unavailable" {
				kube.ClearActions()
				require.ErrorIs(t, executor.run(t.Context(), rotationPublish), errCertificateObserverUnavailable)
				require.Empty(t, kube.Actions(), "missing observation coverage/access fails before Lease or any other API mutation")
				return
			}
			// These are explicit orchestration fixtures, not real authenticated
			// observers, workload rollouts, Helm execution, or product acceptance.
			w.observeLoaded = func(ctx context.Context, _ certificateLifecycle) error { return ctx.Err() }
			w.observeServing = func(ctx context.Context, _ certificateLifecycle) error { return ctx.Err() }
			applied := map[rotationPhase]int{}
			executor.applyPhaseFixture = func(ctx context.Context) error {
				applied[w.state.Phase]++
				return w.check(ctx)
			}
			commitCalls := 0
			executor.commitFixture = func(ctx context.Context) (int, error) {
				commitCalls++
				if scenario == "interrupted final reconciliation" && commitCalls == 1 {
					return 0, errors.New("fixture interruption during final Helm reconciliation")
				}
				return w.state.Execution.BaselineVersion + 1, ctx.Err()
			}
			for _, phase := range []rotationPhase{rotationPublish, rotationAdopt, rotationIssue} {
				require.NoError(t, executor.run(t.Context(), phase))
				require.NoError(t, executor.run(t.Context(), phase), "completed phase retry is idempotent")
				resumeExecutionFixture(t, w)
			}
			require.Equal(t, rotationReady, w.state.Phase)
			for _, plane := range w.state.Planes {
				require.NotEqual(t, plane.NewCA, plane.Source.Bundle, "issuance never implicitly retires old trust")
			}
			err = executor.run(t.Context(), rotationRetire)
			if scenario == "interrupted final reconciliation" {
				require.ErrorContains(t, err, "fixture interruption")
				require.Equal(t, rotationComplete, w.state.Phase)
				require.Zero(t, w.state.Execution.FinalReleaseVersion)
				_, err := w.store.aggregationTransitionSnapshot(t.Context())
				require.ErrorContains(t, err, "complete the CA rotation")
				resumeExecutionFixture(t, w)
				require.NoError(t, executor.run(t.Context(), rotationRetire))
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, rotationComplete, w.state.Phase)
			require.Equal(t, 2, w.state.Execution.FinalReleaseVersion)
			require.Equal(t, 1, applied[rotationAdopt])
			require.Equal(t, 1, applied[rotationIssue])
			for _, plane := range w.state.Planes {
				require.Equal(t, plane.NewCA, plane.Source.Bundle)
			}
			require.NoError(t, w.checkAggregationTrust(t.Context()))
			before := commitCalls
			require.NoError(t, executor.run(t.Context(), rotationRetire))
			require.Equal(t, before, commitCalls)
		})
	}
}

// TestCertificateLifecyclePublicPhaseReplaysPendingPlane interrupts the second plane's
// public-source write and reruns the whole phase, as a new invocation would.
func TestCertificateLifecyclePublicPhaseReplaysPendingPlane(t *testing.T) {
	t.Parallel()
	for _, phase := range []rotationPhase{rotationPublish, rotationRetire, rotationRecover} {
		for _, point := range []string{"before write", "before receipt"} {
			t.Run(string(phase)+" "+point, func(t *testing.T) {
				t.Parallel()
				w := lifecycleExecutionFixture(t)
				executor := loadedTrustExecutorFixture(t, w)
				w.observeLoaded = func(ctx context.Context, _ certificateLifecycle) error { return ctx.Err() }
				executor.commitFixture = func(ctx context.Context) (int, error) { return w.state.Execution.BaselineVersion + 1, ctx.Err() }
				revision := map[rotationPhase]string{rotationPublish: "/publish", rotationRetire: "/complete", rotationRecover: "/recover"}[phase]
				setup := map[rotationPhase][]rotationPhase{rotationRetire: {rotationPublish, rotationAdopt, rotationIssue}, rotationRecover: {rotationPublish}}[phase]
				for _, step := range setup {
					require.NoError(t, executor.run(t.Context(), step))
					resumeExecutionFixture(t, w)
				}
				fail := true
				kube := w.store.kube.(*kubefake.Clientset)
				kube.PrependReactor("update", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
					object := action.(k8stesting.UpdateAction).GetObject()
					switch typed := object.(type) {
					case *corev1.Secret:
						if !fail || point != "before write" || typed.Name != ucpAPIServerTrustSecretName {
							return false, nil, nil
						}
					case *corev1.ConfigMap:
						if !fail || point != "before receipt" || typed.Name != rotationJournalName {
							return false, nil, nil
						}
						next, err := decodeCertificateLifecycle(typed, w.store.namespace, w.store.release, w.store.now())
						require.NoError(t, err)
						if next.Execution.PendingSource != nil || next.Planes["aggregation"].Source.Revision != w.state.ID+revision {
							return false, nil, nil
						}
					default:
						return false, nil, nil
					}
					fail = false
					return true, nil, errors.New("fixture interruption")
				})
				require.ErrorContains(t, executor.run(t.Context(), phase), "fixture interruption")
				resumeExecutionFixture(t, w)
				require.NotNil(t, w.state.Execution.PendingSource)
				require.Equal(t, "aggregation", w.state.Execution.PendingSource.Plane)
				require.NoError(t, executor.run(t.Context(), phase))
				resumeExecutionFixture(t, w)
				require.Nil(t, w.state.Execution.PendingSource)
				for _, name := range []string{"internal", "aggregation"} {
					require.Equal(t, w.state.ID+revision, w.state.Planes[name].Source.Revision)
				}
			})
		}
	}
}

// loadedTrustExecutorFixture runs phases on host fixtures; callers inject only the
// loaded-trust transport, so the production predicate decides every barrier.
func loadedTrustExecutorFixture(t *testing.T, w *certificateExecutionWriter) *certificateLifecycleExecutor {
	t.Helper()
	pinInjectorFixture(t, w)
	target := &certificateTarget{Mode: w.state.Mode, Provider: w.state.Provider, Values: map[string]any{}}
	var err error
	w.state.Execution.TargetValuesSHA256, err = bootstrapDigest(target.Values)
	require.NoError(t, err)
	executor := &certificateLifecycleExecutor{writer: w, target: target, options: NewDefaultClusterOptions()}
	executor.applyPhaseFixture = w.check
	w.observeServing = func(ctx context.Context, _ certificateLifecycle) error { return ctx.Err() }
	return executor
}

// failClosedWait bounds waits that never pass. pollUntil checks immediately, so a
// short deadline still exercises at least one observation.
const failClosedWait = 300 * time.Millisecond

func TestCertificateLifecycleLoadedTrustBarriers(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"engine has no producer", "every consumer reports"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			w := lifecycleExecutionFixture(t)
			executor := loadedTrustExecutorFixture(t, w)
			executor.commitFixture = func(ctx context.Context) (int, error) { return w.state.Execution.BaselineVersion + 1, ctx.Err() }
			old, next := caFingerprint(t, w.state.Planes["internal"].OldCA), caFingerprint(t, w.state.Planes["internal"].NewCA)
			observed, afterRetirement := map[rotationPhase]int{}, 0
			// Consumers keep the retired CA for one observation after the new-only source lands.
			executor.observeLoadedTrust = func(_ context.Context, target LoadedTrustTarget) (LoadedTrustObservation, error) {
				observed[w.state.Phase]++
				require.Equal(t, w.state.Planes["aggregation"].Source.Bundle, target.AggregationCA)
				observation := loadedObservation(old, next)
				if internal := w.state.Planes["internal"]; bytes.Equal(internal.Source.Bundle, internal.NewCA) {
					if afterRetirement++; afterRetirement > 1 {
						observation = loadedObservation(next)
					}
				}
				if scenario == "engine has no producer" {
					observation = withoutEngineProducer(observation)
				}
				return observation, nil
			}
			w.observeLoaded = executor.observeLoaded

			require.NoError(t, executor.run(t.Context(), rotationPublish))
			resumeExecutionFixture(t, w)
			if scenario == "engine has no producer" {
				ctx, cancel := context.WithTimeout(t.Context(), failClosedWait)
				defer cancel()
				err := executor.run(ctx, rotationAdopt)
				require.ErrorContains(t, err, "radius-project/radius#14047")
				require.Equal(t, rotationAdopt, w.state.Phase, "an unproven barrier never advances the journal")
				require.Positive(t, observed[rotationAdopt])
				return
			}
			for _, phase := range []rotationPhase{rotationAdopt, rotationIssue, rotationRetire} {
				require.NoError(t, executor.run(t.Context(), phase))
				resumeExecutionFixture(t, w)
			}
			require.Equal(t, rotationComplete, w.state.Phase)
			require.Greater(t, afterRetirement, 1, "completion waits until the retired CA is unloaded")
		})
	}
}

func TestCertificateLifecycleRecovery(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"from publish", "after adoption", "consumer keeps the target", "issuance interrupted", "after issuance"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			// An issuerRef to caSecret switch, so recovery must restore a mode that differs from the target.
			w := lifecycleExecutionFixtureWith(t, bootstrapStoreFixture(t), lifecycleExecutionOptions{previousMode: "issuerRef"})
			executor := loadedTrustExecutorFixture(t, w)
			old, next := caFingerprint(t, w.state.Planes["internal"].OldCA), caFingerprint(t, w.state.Planes["internal"].NewCA)
			keepsTarget := scenario == "consumer keeps the target"
			// Ends the unproven recovery once it has observed the abandoned target, so the
			// failure never depends on how long the journal writes before the barrier take.
			stopRecovery := func() {}
			executor.observeLoadedTrust = func(_ context.Context, target LoadedTrustTarget) (LoadedTrustObservation, error) {
				require.Equal(t, w.state.Planes["aggregation"].Source.Bundle, target.AggregationCA)
				if w.state.Phase == rotationRecovering {
					stopRecovery()
				}
				observation := loadedObservation(old, next)
				if internal := w.state.Planes["internal"]; bytes.Equal(internal.Source.Bundle, internal.OldCA) && !keepsTarget {
					observation = loadedObservation(old)
				}
				return observation, nil
			}
			w.observeLoaded = executor.observeLoaded

			require.NoError(t, executor.run(t.Context(), rotationPublish))
			resumeExecutionFixture(t, w)
			if scenario == "after adoption" || scenario == "after issuance" || scenario == "issuance interrupted" || keepsTarget {
				require.NoError(t, executor.run(t.Context(), rotationAdopt))
				resumeExecutionFixture(t, w)
			}
			if scenario == "issuance interrupted" {
				// An issuer mutation is journaled before it reaches the cluster.
				require.NoError(t, withIdentityOperation(t.Context(), w.store.kube, w.store.namespace, func(operation *identityOperation) error {
					w.operation = operation
					next, err := cloneCertificateLifecycle(w.state)
					require.NoError(t, err)
					next.Execution.PendingResource = "Issuer/staged-root"
					return w.save(t.Context(), next)
				}))
				resumeExecutionFixture(t, w)
				require.ErrorContains(t, executor.run(t.Context(), rotationRecover), "forward-only")
				resumeExecutionFixture(t, w)
				require.Equal(t, rotationIssue, w.state.Phase)
				return
			}
			if scenario == "after issuance" {
				require.NoError(t, executor.run(t.Context(), rotationIssue))
				resumeExecutionFixture(t, w)
				err := executor.run(t.Context(), rotationRecover)
				require.ErrorContains(t, err, "forward-only from issue onward: resume with --ca-rotation-phase retire")
				require.Equal(t, rotationReady, w.state.Phase)
				return
			}

			if keepsTarget {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stopRecovery = cancel
				require.ErrorContains(t, executor.run(ctx, rotationRecover), "abandoned target internal CA")
				stopRecovery = func() {}
				resumeExecutionFixture(t, w)
				require.Equal(t, rotationRecovering, w.state.Phase, "unproven recovery stays resumable")
				require.EqualError(t, executor.run(t.Context(), rotationPublish), "certificate lifecycle is recovering; resume with --ca-rotation-phase recover",
					"an unfinished recovery cannot be replaced by a new publish")
				keepsTarget = false
			}
			require.NoError(t, executor.run(t.Context(), rotationRecover))
			resumeExecutionFixture(t, w)
			require.Equal(t, rotationReverted, w.state.Phase)
			for name, plane := range w.state.Planes {
				require.Equal(t, plane.OldCA, plane.Source.Bundle)
				require.Equal(t, w.state.ID+"/recover", plane.Source.Revision)
				object, _, err := w.readSource(t.Context(), name)
				require.NoError(t, err)
				require.Equal(t, "issuerRef", object.GetAnnotations()["radius.io/certificate-mode"], "recovery restores the previous mode")
				if name == "aggregation" {
					ref := plane.Previous.Issuer.Reference
					require.JSONEq(t, `{"group":"`+ref.Group+`","kind":"`+ref.Kind+`","name":"`+ref.Name+`"}`,
						object.GetAnnotations()["radius.io/issuer-ref"], "recovery restores the previous external issuer")
				}
			}
			require.NoError(t, w.checkAggregationTrust(t.Context()))
			// A new publish may replace only a journal whose recorded material still checks.
			require.NoError(t, w.store.checkCertificateLifecycleRecovery(t.Context(), w.journal))
			require.NoError(t, executor.run(t.Context(), rotationRecover), "a reverted lifecycle is idempotent")
			require.ErrorContains(t, executor.run(t.Context(), rotationAdopt), "reverted")
			guard := &Impl{newRotationStore: func(string, string) (*rotationStore, error) { return w.store, nil }}
			for _, operation := range []string{"upgrade", "uninstall", "rollback"} {
				err := guard.guardCertificateRotation(t.Context(), "", w.store.namespace, operation, nil)
				require.ErrorContains(t, err, "so "+operation+" is blocked until a new CA lifecycle completes")
				require.ErrorContains(t, err, "To clear this state, run 'rad upgrade kubernetes --ca-rotation-phase publish'")
			}
		})
	}
}

// certificateRotationRunFixture stages a prepared caSecret lifecycle behind the real
// selected chart and an in-memory Helm release, so runCertificateRotation runs end to
// end with only the Helm client, cluster clients and loaded-trust transport injected.
func certificateRotationRunFixture(t *testing.T, observe loadedTrustObserveFunc) (*Impl, ClusterOptions, *certificateExecutionWriter) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	k8sutil.WriteKubeconfig(t, path, "test", map[string]string{"test": "https://127.0.0.1:1"})
	t.Setenv("KUBECONFIG", path)

	w := lifecycleExecutionFixtureWith(t, bootstrapStoreFixture(t), lifecycleExecutionOptions{sharedTarget: true})
	pinInjectorFixture(t, w)
	signer := w.state.Planes["internal"].Signer
	selected, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	values := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}
	release := &releasev1.Release{Name: w.store.release, Namespace: w.store.namespace, Version: 1,
		Chart: selected, Config: values, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), w.store.release).Return(release, nil).AnyTimes()
	impl := &Impl{Helm: client, observeLoadedTrust: observe,
		newRotationStore:     func(string, string) (*rotationStore, error) { return w.store, nil },
		newCertificateClient: func(string) (kubernetes.Interface, error) { return w.store.kube, nil }}
	options := NewDefaultClusterOptions()
	options.Certificates.CASecret = signer.Name

	target, _, err := impl.prepareCertificateTarget(t.Context(), options, selected, copyValues(values), "test")
	require.NoError(t, err)
	w.state.Execution.ChartSHA256, err = bootstrapDigest(selected)
	require.NoError(t, err)
	w.state.Execution.BaselineValuesSHA256, err = bootstrapDigest(values)
	require.NoError(t, err)
	w.state.Execution.TargetValuesSHA256, err = bootstrapDigest(target.Values)
	require.NoError(t, err)
	w.state.Execution.TargetSelection = recordedTargetSelection(options.Certificates, target)
	saveJournalFixture(t, w)
	return impl, options, w
}

func saveJournalFixture(t *testing.T, w *certificateExecutionWriter) {
	t.Helper()
	require.NoError(t, withIdentityOperation(t.Context(), w.store.kube, w.store.namespace, func(operation *identityOperation) error {
		w.operation = operation
		return w.save(t.Context(), w.state)
	}))
}

// TestCertificateRotationRunLogsPhaseReplay proves that requesting a phase the
// lifecycle has passed changes nothing and tells the operator which phase to resume.
func TestCertificateRotationRunLogsPhaseReplay(t *testing.T) {
	impl, options, w := overlapRotationRunFixture(t)
	options.Certificates.RotationPhase = string(rotationPublish)
	require.NoError(t, impl.runCertificateRotation(t.Context(), options, "test", false))
	resumeExecutionFixture(t, w)
	require.Equal(t, rotationAdopt, w.state.Phase)
	var logs []string
	impl.logger = func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) }
	before := readJournalFixture(t, w)

	require.NoError(t, impl.runCertificateRotation(t.Context(), options, "test", false))
	require.Equal(t, before, readJournalFixture(t, w))
	require.Equal(t, []string{fmt.Sprintf("CA rotation %s is already in phase adopt; requested phase publish has nothing to do. Resume with --ca-rotation-phase adopt.", w.state.ID)}, logs)
}

// TestCertificateRotationRunResumesRecordedSelection proves adopt, issue and retire
// need no flags: the run rebuilds the target from the journaled public selection,
// which must reproduce the recorded target values.
func TestCertificateRotationRunResumesRecordedSelection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		selection   func(signer string) *certificateTargetSelection
		foreignEdit bool
		err         string
	}{
		{name: "recorded selection"},
		{name: "tampered selection", err: "retry differs from the recorded certificate mode or provider",
			selection: func(string) *certificateTargetSelection { return &certificateTargetSelection{} }},
		{name: "malformed selection", err: "must choose one CA Secret or issuer", foreignEdit: true},
		{name: "journal without a selection", err: "no durable target selection",
			selection: func(string) *certificateTargetSelection { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			impl, options, w := overlapRotationRunFixture(t)
			signer := options.Certificates.CASecret
			options.Certificates.RotationPhase = string(rotationPublish)
			require.NoError(t, impl.runCertificateRotation(t.Context(), options, "test", false))
			resumeExecutionFixture(t, w)
			require.Equal(t, &certificateTargetSelection{CASecret: signer}, w.state.Execution.TargetSelection)
			if tc.selection != nil {
				w.state.Execution.TargetSelection = tc.selection(signer)
				saveJournalFixture(t, w)
			}
			if tc.foreignEdit {
				// The writer refuses to persist a malformed selection, so edit the stored journal.
				journal := readJournalFixture(t, w)
				recorded := `"targetSelection":{"caSecret":"` + signer + `"}`
				data := journal.Data[rotationJournalKey]
				require.Contains(t, data, recorded)
				journal.Data[rotationJournalKey] = strings.Replace(data, recorded,
					`"targetSelection":{"caSecret":"`+signer+`","certIssuer":"Issuer/radius"}`, 1)
				_, err := w.store.kube.CoreV1().ConfigMaps(w.store.namespace).Update(t.Context(), journal, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			before := readJournalFixture(t, w)
			kube := w.store.kube.(*kubefake.Clientset)
			kube.ClearActions()

			// A fresh invocation that names only the phase.
			resume := NewDefaultClusterOptions()
			resume.Certificates.RotationPhase = string(rotationAdopt)
			err := impl.runCertificateRotation(t.Context(), resume, "test", true)
			if tc.err == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.err)
			requireOnlyReads(t, kube, "a refused resume")
			require.Equal(t, before, readJournalFixture(t, w))
		})
	}
}

func TestCertificateRotationRunLoadedTrust(t *testing.T) {
	for _, scenario := range []string{"success", "engine has no producer"} {
		t.Run(scenario, func(t *testing.T) {
			var w *certificateExecutionWriter
			observations := 0
			// Only the transport is a fixture; runCertificateRotation wires the production predicates.
			observe := func(_ context.Context, target LoadedTrustTarget) (LoadedTrustObservation, error) {
				observations++
				require.Equal(t, w.store.namespace, target.Namespace)
				require.Equal(t, w.state.Planes["aggregation"].Source.Bundle, target.AggregationCA)
				internal := w.state.Planes["internal"]
				old := caFingerprint(t, internal.OldCA)
				observation := loadedObservation(old)
				if !bytes.Equal(internal.Source.Bundle, internal.OldCA) {
					observation = loadedObservation(old, caFingerprint(t, internal.NewCA))
				}
				if scenario == "engine has no producer" {
					observation = withoutEngineProducer(observation)
				}
				return observation, nil
			}
			impl, options, fixture := certificateRotationRunFixture(t, observe)
			w = fixture
			options.Certificates.RotationPhase = string(rotationPublish)
			before := readJournalFixture(t, w)
			kube := w.store.kube.(*kubefake.Clientset)
			kube.ClearActions()

			err := impl.runCertificateRotation(t.Context(), options, "test", false)
			require.NotZero(t, observations)
			if scenario == "success" {
				require.NoError(t, err)
				resumeExecutionFixture(t, w)
				// The publish barrier passed, so the journal waits for adoption.
				require.Equal(t, rotationAdopt, w.state.Phase)
				for _, plane := range w.state.Planes {
					require.Equal(t, w.state.ID+"/publish", plane.Source.Revision)
					require.True(t, bytes.Contains(plane.Source.Bundle, plane.OldCA) && bytes.Contains(plane.Source.Bundle, plane.NewCA),
						"publish overlaps the previous and target CAs")
				}
				return
			}
			require.ErrorContains(t, err, "CA lifecycle blocked before mutation")
			require.ErrorContains(t, err, "radius-project/radius#14047")
			requireOnlyReads(t, kube, "a blocked rotation")
			require.Equal(t, before, readJournalFixture(t, w))
		})
	}
}

// overlapRotationRunFixture is certificateRotationRunFixture with every consumer
// reporting both the previous and the target internal CA.
func overlapRotationRunFixture(t *testing.T) (*Impl, ClusterOptions, *certificateExecutionWriter) {
	t.Helper()
	var w *certificateExecutionWriter
	impl, options, w := certificateRotationRunFixture(t, func(context.Context, LoadedTrustTarget) (LoadedTrustObservation, error) {
		internal := w.state.Planes["internal"]
		return loadedObservation(caFingerprint(t, internal.OldCA), caFingerprint(t, internal.NewCA)), nil
	})
	return impl, options, w
}

func requireOnlyReads(t *testing.T, kube *kubefake.Clientset, what string) {
	t.Helper()
	for _, action := range kube.Actions() {
		require.Contains(t, []string{"get", "list", "watch"}, action.GetVerb(), "%s must not mutate: %v", what, action)
	}
}

func readJournalFixture(t *testing.T, w *certificateExecutionWriter) *corev1.ConfigMap {
	t.Helper()
	journal, err := w.store.kube.CoreV1().ConfigMaps(w.store.namespace).Get(t.Context(), rotationJournalName, metav1.GetOptions{})
	require.NoError(t, err)
	return journal
}

// TestCertificateRotationRunRefusesBeforeWrite proves each entrypoint veto holds for
// --preflight-only and for execution alike, before any write:
//   - phase admission: only publish and recover accept the fixture's CA selection, so
//     recovering an interrupted prepare is the end-to-end veto; executor tests cover the rest.
//   - a cainjector source other than the lifecycle's public source would undo each trust write.
//   - a failed or pending latest revision would later be rejected by the phase render.
func TestCertificateRotationRunRefusesBeforeWrite(t *testing.T) {
	for _, test := range []struct {
		name  string
		phase rotationPhase
		setup func(t *testing.T, impl *Impl, w *certificateExecutionWriter)
		want  string
	}{
		{name: "recover while preparing", phase: rotationRecover, want: "still preparing"},
		{name: "foreign injection source", phase: rotationPublish, want: "does not inject trust from",
			setup: func(t *testing.T, _ *Impl, w *certificateExecutionWriter) {
				api, err := w.store.dynamic.Resource(apiServiceResource).Get(t.Context(), radiusAPIService, metav1.GetOptions{})
				require.NoError(t, err)
				annotations := api.GetAnnotations()
				annotations[injectCAFromSecretAnnotation] = w.store.namespace + "/" + ucpAPIServerCASecretName
				api.SetAnnotations(annotations)
				_, err = w.store.dynamic.Resource(apiServiceResource).Update(t.Context(), api, metav1.UpdateOptions{})
				require.NoError(t, err)
			}},
		{name: "unfinished provider transition", phase: rotationPublish, want: "finish the provider transition",
			setup: func(t *testing.T, _ *Impl, w *certificateExecutionWriter) {
				_, err := w.store.kube.CoreV1().ConfigMaps(w.store.namespace).Create(t.Context(), &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: identityProviderJournal, Namespace: w.store.namespace,
						UID: "provider-uid", ResourceVersion: "1", Labels: map[string]string{identityProviderMarker: w.store.release}},
					Data: map[string]string{identityProviderStateKey: `{"version":2,"plan":{"to":"x"},"phase":"prepare"}`}}, metav1.CreateOptions{})
				require.NoError(t, err)
			}},
		{name: "unfinished initial bootstrap", phase: rotationPublish, want: "complete initial certificate bootstrap",
			setup: func(t *testing.T, _ *Impl, w *certificateExecutionWriter) {
				namespace, err := w.store.kube.CoreV1().Namespaces().Get(t.Context(), w.store.namespace, metav1.GetOptions{})
				require.NoError(t, err)
				namespace.Annotations = map[string]string{initialCertificateIntent: "recorded"}
				_, err = w.store.kube.CoreV1().Namespaces().Update(t.Context(), namespace, metav1.UpdateOptions{})
				require.NoError(t, err)
			}},
		{name: "failed release", phase: rotationPublish, want: "latest Radius release revision to be deployed",
			setup: releaseStatusFixture(releasecommon.StatusFailed)},
		{name: "pending release", phase: rotationPublish, want: "latest Radius release revision to be deployed",
			setup: releaseStatusFixture(releasecommon.StatusPendingUpgrade)},
	} {
		t.Run(test.name, func(t *testing.T) {
			impl, options, w := overlapRotationRunFixture(t)
			if test.setup != nil {
				test.setup(t, impl, w)
			}
			options.Certificates.RotationPhase = string(test.phase)
			kube := w.store.kube.(*kubefake.Clientset)
			kube.ClearActions()
			for _, readOnly := range []bool{true, false} {
				require.ErrorContains(t, impl.runCertificateRotation(t.Context(), options, "test", readOnly), test.want, "readOnly=%v", readOnly)
			}
			requireOnlyReads(t, kube, "a refused rotation")
		})
	}
}

func releaseStatusFixture(status releasecommon.Status) func(*testing.T, *Impl, *certificateExecutionWriter) {
	return func(t *testing.T, impl *Impl, w *certificateExecutionWriter) {
		release, err := impl.Helm.RunHelmGet(nil, w.store.release)
		require.NoError(t, err)
		release.Info.Status = status
	}
}

// TestCertificateLifecycleRefusesUnfinishableInternalSteps proves the entrypoint gate
// refuses internal-plane steps production cannot finish: a selfSigned signer-source
// publish (which would strand at prepare) and issuance without a serving observer.
func TestCertificateLifecycleRefusesUnfinishableInternalSteps(t *testing.T) {
	t.Parallel()
	byo := certificateLifecyclePlane{Affected: true, Previous: &certificatePlaneSnapshot{Mode: "caSecret"}}
	byo.Source.Kind = "ConfigMap"
	selfSigned := byo
	selfSigned.Previous = &certificatePlaneSnapshot{Mode: "selfSigned"}
	for _, test := range []struct {
		name      string
		phase     rotationPhase
		requested rotationPhase
		internal  certificateLifecyclePlane
		want      string
	}{
		{"selfSigned previous publish", certificatePrepare, rotationPublish, selfSigned, "signer-source handoff that is not yet implemented (#14047)"},
		{"BYO publish", certificatePrepare, rotationPublish, byo, ""},
		{"internal issuance", rotationIssue, rotationIssue, byo, errCertificateObserverUnavailable.Error()},
		{"aggregation-only issuance", rotationIssue, rotationIssue, certificateLifecyclePlane{}, ""},
	} {
		state := certificateLifecycle{Mode: "caSecret", Phase: test.phase, Execution: &certificateLifecycleExecution{},
			Planes: map[string]certificateLifecyclePlane{"internal": test.internal}}
		err := checkCertificateLifecycleFinishable(state, test.requested)
		if test.want == "" {
			require.NoError(t, err, test.name)
		} else {
			require.ErrorContains(t, err, test.want, test.name)
		}
	}
}

func TestCertificateRotationRunReplacesRevertedLifecycle(t *testing.T) {
	var w *certificateExecutionWriter
	// The observer reports what each consumer would load from the journaled internal source.
	observe := func(context.Context, LoadedTrustTarget) (LoadedTrustObservation, error) {
		resumeExecutionFixture(t, w)
		internal := w.state.Planes["internal"]
		if bytes.Equal(internal.Source.Bundle, internal.OldCA) {
			return loadedObservation(caFingerprint(t, internal.OldCA)), nil
		}
		return loadedObservation(caFingerprint(t, internal.OldCA), caFingerprint(t, internal.NewCA)), nil
	}
	impl, options, fixture := certificateRotationRunFixture(t, observe)
	w = fixture
	reverted := w.state.ID
	initial, err := cloneCertificateLifecycle(w.state)
	require.NoError(t, err)

	options.Certificates.RotationPhase = string(rotationPublish)
	require.NoError(t, impl.runCertificateRotation(t.Context(), options, "test", false))
	options.Certificates.RotationPhase = string(rotationRecover)
	require.NoError(t, impl.runCertificateRotation(t.Context(), options, "test", false))
	resumeExecutionFixture(t, w)
	require.Equal(t, reverted, w.state.ID)
	require.Equal(t, rotationReverted, w.state.Phase)

	// Only publish may start over from a reverted lifecycle; another phase keeps it.
	options.Certificates.RotationPhase = string(rotationAdopt)
	require.Error(t, impl.runCertificateRotation(t.Context(), options, "test", false))
	resumeExecutionFixture(t, w)
	require.Equal(t, reverted, w.state.ID)
	require.Equal(t, rotationReverted, w.state.Phase)

	// A publish re-plans instead of resuming the reverted lifecycle. This fixture stages
	// pre-planned identities rather than the chart's installed objects, so planning
	// fails, and the failure leaves the reverted journal in place.
	before := readJournalFixture(t, w)
	options.Certificates.RotationPhase = string(rotationPublish)
	require.ErrorContains(t, impl.runCertificateRotation(t.Context(), options, "test", false), "cannot plan the selected certificate transition")
	require.Equal(t, before, readJournalFixture(t, w))

	// The planned lifecycle then replaces the reverted journal through the writer and
	// executor that runCertificateRotation builds after planning.
	resumeExecutionFixture(t, w)
	planned, err := cloneCertificateLifecycle(initial)
	require.NoError(t, err)
	planned.ID, planned.CreatedAt = uuid.NewString(), w.store.now()
	for name, plane := range planned.Planes {
		plane.Source = w.state.Planes[name].Source
		plane.Previous.Source = plane.Source
		planned.Planes[name] = plane
	}
	release, err := impl.Helm.RunHelmGet(nil, w.store.release)
	require.NoError(t, err)
	target, imports, err := impl.prepareCertificateTarget(t.Context(), options, release.Chart, copyValues(release.Config), "test")
	require.NoError(t, err)
	writer := &certificateExecutionWriter{store: w.store, state: planned, journal: w.journal}
	executor := &certificateLifecycleExecutor{writer: writer, impl: impl, options: options, selected: release.Chart,
		target: target, imports: imports, kubeContext: "test", observeLoadedTrust: observe}
	writer.observeLoaded = executor.observeLoaded
	writer.observeServing = func(ctx context.Context, _ certificateLifecycle) error { return ctx.Err() }
	require.NoError(t, executor.run(t.Context(), rotationPublish))
	resumeExecutionFixture(t, w)
	require.Equal(t, planned.ID, w.state.ID, "a new publish replaces the reverted lifecycle")
	require.Equal(t, before.UID, w.journal.UID, "the replacement reuses the journal object")
	require.Equal(t, rotationAdopt, w.state.Phase)
	for _, plane := range w.state.Planes {
		require.Equal(t, w.state.ID+"/publish", plane.Source.Revision)
	}
}

func TestPollUntilKeepsCauseAtDeadline(t *testing.T) {
	t.Parallel()
	cause := errors.New("consumer not observed")
	ctx, cancel := context.WithTimeout(t.Context(), failClosedWait)
	defer cancel()
	calls := 0
	err := pollUntil(ctx, "waiting", func(context.Context) error { return nil }, func(ctx context.Context) error {
		calls++
		if calls == 1 {
			return cause
		}
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, cause, "a check interrupted by the deadline must not hide the earlier failure")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
