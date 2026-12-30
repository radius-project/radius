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
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// externalRunFixture is a selfSigned installation on the external provider with no
// CA journal. Its fake cert-manager issues radius-ca only while issue is set, and
// leaves a partly issued key Secret while partial is set.
type externalRunFixture struct {
	*providerRunFixture
	issue, partial bool
}

func newExternalRunFixture(t *testing.T) *externalRunFixture {
	t.Helper()
	f := &externalRunFixture{providerRunFixture: newProviderRunFixture(t), issue: true}
	store := f.w.store
	kube := store.kube.(*kubefake.Clientset)
	// Start external: no CA journal, and an APIService the provider owns.
	require.NoError(t, kube.CoreV1().ConfigMaps(store.namespace).Delete(t.Context(), rotationJournalName, metav1.DeleteOptions{}))
	api, err := store.dynamic.Resource(apiServiceResource).Get(t.Context(), radiusAPIService, metav1.GetOptions{})
	require.NoError(t, err)
	annotations := api.GetAnnotations()
	delete(annotations, rotationJournalUID)
	delete(annotations, rotationRevision)
	api.SetAnnotations(annotations)
	_, err = store.dynamic.Resource(apiServiceResource).Update(t.Context(), api, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.installed = authz.TLSProviderExternal

	selected, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	f.executor.selected = selected
	f.executor.values = map[string]any{"global": map[string]any{"rbac": map[string]any{
		"enabled": true, "tls": map[string]any{"provider": "radius"},
		"certificates": map[string]any{"mode": "selfSigned"},
	}}}
	f.executor.apply = func(ctx context.Context, scaleUp func(context.Context) error) (int, error) {
		f.installed, f.applied = authz.TLSProviderRadius, f.applied+1
		return 2, scaleUp(ctx)
	}
	f.loaded = func(ctx context.Context) ([]string, error) {
		if f.installed != authz.TLSProviderRadius {
			return nil, nil
		}
		current, err := store.currentInternalCA(ctx)
		return []string{current}, err
	}

	created := func(action k8stesting.Action) (bool, runtime.Object, error) {
		object := action.(k8stesting.CreateAction).GetObject()
		accessor, err := meta.Accessor(object)
		require.NoError(t, err)
		accessor.SetCreationTimestamp(metav1.NewTime(store.now()))
		accessor.SetGeneration(1)
		return false, nil, nil
	}
	store.dynamic.(interface {
		PrependReactor(string, string, k8stesting.ReactionFunc)
	}).PrependReactor("create", "*", created)
	kube.PrependReactor("create", "*", created)
	kube.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() != providerInternalRoot {
			return false, nil, nil
		}
		if _, err := kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), store.namespace, providerInternalRoot); err == nil {
			return false, nil, nil
		}
		root, err := store.dynamic.Resource(rotationCertificateResource).Namespace(store.namespace).Get(t.Context(), providerInternalRoot, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || !f.issue && !f.partial {
			return false, nil, nil
		}
		require.NoError(t, err)
		owner := []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: providerInternalRoot, UID: root.GetUID()}}
		if f.partial {
			key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "radius-ca-x7k2p", Namespace: store.namespace,
				UID: "next-key-" + root.GetUID(), ResourceVersion: "1", OwnerReferences: owner}}
			if _, err := kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), store.namespace, key.Name); err != nil {
				require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("secrets"), key, store.namespace))
			}
		}
		// Reactors cannot recursively acquire the fake client's lock.
		secret := issuedTestCASecret(t, store, providerInternalRoot, "issued-"+root.GetUID())
		secret.CreationTimestamp = metav1.NewTime(store.now())
		secret.Annotations["radapp.io/release-name"], secret.Annotations["radapp.io/release-namespace"] = store.release, store.namespace
		require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("secrets"), secret, store.namespace))
		if f.issue && !f.partial {
			root.Object["status"] = map[string]any{"conditions": []any{map[string]any{
				"type": "Ready", "status": "True", "observedGeneration": root.GetGeneration(),
			}}}
			_, err = store.dynamic.Resource(rotationCertificateResource).Namespace(store.namespace).Update(t.Context(), root, metav1.UpdateOptions{})
			require.NoError(t, err)
		}
		return true, secret.DeepCopy(), nil
	})
	return f
}

func (f *externalRunFixture) request() providerTransitionRequest {
	return providerTransitionRequest{Source: authz.TLSProviderExternal, Target: authz.TLSProviderRadius,
		Mode: authz.ModeEnforce, BaselineRevision: 1, ConfirmOutage: true, CertificateMode: "selfSigned"}
}

// leftover creates an object an earlier radius provider left behind.
func (f *externalRunFixture) leftover(t *testing.T, name string) types.UID {
	t.Helper()
	store := f.w.store
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: store.namespace, UID: types.UID("leftover-" + name),
		Annotations: map[string]string{"cert-manager.io/certificate-name": name,
			"radapp.io/release-name": store.release, "radapp.io/release-namespace": store.namespace}},
		Type: corev1.SecretTypeTLS}
	created, err := store.kube.CoreV1().Secrets(store.namespace).Create(t.Context(), secret, metav1.CreateOptions{})
	require.NoError(t, err)
	return created.UID
}

func (f *externalRunFixture) exists(t *testing.T, kind, name string) bool {
	t.Helper()
	get, _ := f.executor.pinnedAccessor(kind)
	object, err := get(t.Context(), name)
	require.NoError(t, err)
	return object != nil
}

// storedCAJournal reads and decodes the CA lifecycle journal.
func storedCAJournal(t *testing.T, store *rotationStore) (*corev1.ConfigMap, certificateLifecycle) {
	t.Helper()
	journal, err := store.kube.CoreV1().ConfigMaps(store.namespace).Get(t.Context(), rotationJournalName, metav1.GetOptions{})
	require.NoError(t, err)
	state, err := decodeCertificateLifecycle(journal, store.namespace, store.release, store.now())
	require.NoError(t, err)
	return journal, state
}

func TestProviderTransitionRunsExternalToRadius(t *testing.T) {
	t.Parallel()
	f := newExternalRunFixture(t)
	require.True(t, f.exists(t, "ConfigMap", "radius-mtls-ca"), "the fixture keeps the earlier radius public source")
	f.leftover(t, "ucp-spiffe")
	require.NoError(t, f.executor.run(t.Context(), f.request()))

	state := f.journal(t)
	require.Equal(t, providerComplete, state.Phase)
	require.Nil(t, state.Plan.CARewrite, "no CA journal to rewrite")
	stage := state.Plan.Internal
	require.NotNil(t, stage)
	require.ElementsMatch(t, []string{"ConfigMap/radius-mtls-ca", "Secret/ucp-spiffe"}, pinNames(stage.Leftovers))
	require.NotNil(t, stage.Root)
	require.NotNil(t, stage.Secret)
	require.Nil(t, stage.Issuer, "without a CA journal the chart creates radius-ca-issuer")
	require.False(t, f.exists(t, "ConfigMap", "radius-mtls-ca"))
	require.False(t, f.exists(t, "Secret", "ucp-spiffe"))
	current, err := f.w.store.currentInternalCA(t.Context())
	require.NoError(t, err)
	require.Equal(t, stage.CASHA256, current)
	require.Equal(t, allReplicas(2), f.replicas(t))

	root, err := f.w.store.dynamic.Resource(rotationCertificateResource).Namespace(f.w.store.namespace).Get(t.Context(), providerInternalRoot, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, state.Plan.ID, root.GetAnnotations()[providerTransitionIntent])
	require.True(t, rotationOwned(root, f.w.store.namespace, f.w.store.release), "Helm must adopt the staged root")
}

func pinNames(pins []providerObjectPin) []string {
	var names []string
	for _, pin := range pins {
		names = append(names, pin.Kind+"/"+pin.Name)
	}
	return names
}

func TestProviderTransitionExternalToRadiusRefusals(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, want string
		edit       func(*testing.T, *externalRunFixture)
	}{
		{name: "existing root", want: "Certificate radius-ca already exists", edit: func(t *testing.T, f *externalRunFixture) {
			_, err := f.w.store.dynamic.Resource(rotationCertificateResource).Namespace(f.w.store.namespace).Create(t.Context(),
				&unstructured.Unstructured{Object: map[string]any{"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
					"metadata": map[string]any{"name": providerInternalRoot, "namespace": f.w.store.namespace}}}, metav1.CreateOptions{})
			require.NoError(t, err)
		}},
		{name: "existing issuer", want: "Issuer radius-ca-issuer already exists", edit: func(t *testing.T, f *externalRunFixture) {
			_, err := f.w.store.dynamic.Resource(rotationIssuerResource).Namespace(f.w.store.namespace).Create(t.Context(),
				&unstructured.Unstructured{Object: map[string]any{"apiVersion": "cert-manager.io/v1", "kind": "Issuer",
					"metadata": map[string]any{"name": providerInternalIssuer, "namespace": f.w.store.namespace}}}, metav1.CreateOptions{})
			require.NoError(t, err)
		}},
		{name: "operator Secret with a chart name", want: "Secret radius-system/radius-ca exists but is not a leftover", edit: func(t *testing.T, f *externalRunFixture) {
			_, err := f.w.store.kube.CoreV1().Secrets(f.w.store.namespace).Create(t.Context(), &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: providerInternalRoot, Namespace: f.w.store.namespace}, Type: corev1.SecretTypeTLS}, metav1.CreateOptions{})
			require.NoError(t, err)
		}},
		{name: "owned leftover", want: "Secret radius-system/dynamic-rp-spiffe exists but is not a leftover", edit: func(t *testing.T, f *externalRunFixture) {
			f.leftover(t, "dynamic-rp-spiffe")
			secret, err := f.w.store.kube.CoreV1().Secrets(f.w.store.namespace).Get(t.Context(), "dynamic-rp-spiffe", metav1.GetOptions{})
			require.NoError(t, err)
			secret.OwnerReferences = []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "dynamic-rp", UID: "c"}}
			_, err = f.w.store.kube.CoreV1().Secrets(f.w.store.namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
			require.NoError(t, err)
		}},
		{name: "foreign ConfigMap", want: "ConfigMap radius-system/radius-mtls-ca exists but is not a leftover", edit: func(t *testing.T, f *externalRunFixture) {
			source, err := f.w.store.kube.CoreV1().ConfigMaps(f.w.store.namespace).Get(t.Context(), "radius-mtls-ca", metav1.GetOptions{})
			require.NoError(t, err)
			source.Annotations[helmReleaseNameAnnotation] = "other"
			_, err = f.w.store.kube.CoreV1().ConfigMaps(f.w.store.namespace).Update(t.Context(), source, metav1.UpdateOptions{})
			require.NoError(t, err)
		}},
		{name: "external consumer trusts the leftover CA", want: "reports Radius trust", edit: func(_ *testing.T, f *externalRunFixture) {
			f.observe = func(o LoadedTrustObservation) LoadedTrustObservation {
				o.Consumers[0].Report.Authorities = append(o.Consumers[0].Report.Authorities, loadedObservation("leftover-ca").Consumers[0].Report.Authorities...)
				return o
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newExternalRunFixture(t)
			tt.edit(t, f)
			f.w.store.kube.(*kubefake.Clientset).ClearActions()
			err := f.executor.run(t.Context(), f.request())
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, "blocked before mutation")
			for _, action := range f.w.store.kube.(*kubefake.Clientset).Actions() {
				if action.GetResource().Resource == "leases" {
					continue
				}
				require.Contains(t, []string{"get", "list", "watch"}, action.GetVerb(), "%s %s", action.GetVerb(), action.GetResource())
			}
			require.Equal(t, allReplicas(2), f.replicas(t))
			require.True(t, f.exists(t, "ConfigMap", "radius-mtls-ca"), "no leftover is deleted before the outage starts")
		})
	}
}

func TestProviderTransitionExternalToRadiusRecovery(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		// interrupt makes the stopping phase fail at a chosen staging step.
		interrupt func(*externalRunFixture)
		wantErr   string
		staged    bool
	}{
		{name: "root created, never issued", wantErr: "internal CA issued", interrupt: func(f *externalRunFixture) { f.issue = false }},
		{name: "partly issued", wantErr: "internal CA issued", interrupt: func(f *externalRunFixture) { f.partial = true }},
		{name: "fully staged", wantErr: "past its point of no return", staged: true, interrupt: func(f *externalRunFixture) {
			f.executor.apply = func(context.Context, func(context.Context) error) (int, error) {
				return 0, errors.New("unreachable")
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newExternalRunFixture(t)
			f.leftover(t, "applications-rp-spiffe")
			tt.interrupt(f)
			var err error
			if tt.staged {
				err = f.executor.run(t.Context(), f.request())
			} else {
				err = f.runStalled(t, f.request())
			}
			require.ErrorContains(t, err, tt.wantErr)
			if tt.staged {
				// Applying is the point of no return; recovery is refused.
				require.Equal(t, providerApplying, f.journal(t).Phase)
				require.ErrorContains(t, f.executor.recover(t.Context()), "past its point of no return")
				return
			}
			require.Equal(t, providerStopping, f.journal(t).Phase)
			require.True(t, f.exists(t, "Certificate", providerInternalRoot))
			if f.partial {
				require.True(t, f.exists(t, "Secret", "radius-ca-x7k2p"))
				require.True(t, f.exists(t, "Secret", providerInternalRoot))
			}

			f.issue, f.partial = false, false
			require.NoError(t, f.executor.recover(t.Context()))
			state := f.journal(t)
			require.Equal(t, providerReverted, state.Phase)
			for _, object := range [][2]string{{"Certificate", providerInternalRoot}, {"Secret", providerInternalRoot},
				{"Secret", "radius-ca-x7k2p"}, {"Issuer", providerInternalIssuer}} {
				require.False(t, f.exists(t, object[0], object[1]), "%s %s must not survive recovery", object[0], object[1])
			}
			// Leftovers are not recreated: the external provider never reads them.
			require.False(t, f.exists(t, "ConfigMap", "radius-mtls-ca"))
			require.False(t, f.exists(t, "Secret", "applications-rp-spiffe"))
			require.Equal(t, allReplicas(2), f.replicas(t))
			require.Zero(t, f.applied)
		})
	}
}

// A retry after the leftover radius-ca Secret was deleted must accept the Secret
// cert-manager issues for the new root under the same name.
func TestProviderTransitionRetryAfterLeftoverRootSecret(t *testing.T) {
	t.Parallel()
	f := newExternalRunFixture(t)
	f.leftover(t, providerInternalRoot)
	f.partial = true
	require.ErrorContains(t, f.runStalled(t, f.request()), "internal CA issued")
	require.True(t, f.exists(t, "Secret", providerInternalRoot), "cert-manager reissued radius-ca for the new root")
	f.partial = false
	certificates := f.w.store.dynamic.Resource(rotationCertificateResource).Namespace(f.w.store.namespace)
	root, err := certificates.Get(t.Context(), providerInternalRoot, metav1.GetOptions{})
	require.NoError(t, err)
	root.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": root.GetGeneration()}}}
	_, err = certificates.Update(t.Context(), root, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.executor.run(t.Context(), f.request()))
	require.Equal(t, providerComplete, f.journal(t).Phase)
}

// A staged CA must never be loaded by consumers that stay on the external provider:
// recovery is marked reverted only once every consumer reports external without it.
// Leftovers are deleted only after every workload drains, so a drain that never
// finishes leaves them, pinned and untouched, for recovery.
func TestProviderTransitionExternalRecoveryRejectsStagedTrust(t *testing.T) {
	t.Parallel()
	f := newExternalRunFixture(t)
	uid := f.leftover(t, "applications-rp-spiffe")
	f.addPod(t)
	require.Error(t, f.runStalled(t, f.request()))
	state := f.journal(t)
	require.Equal(t, providerStopping, state.Phase)
	require.Contains(t, state.Plan.Internal.Leftovers, providerObjectPin{Kind: "Secret", Name: "applications-rp-spiffe", UID: uid})
	require.False(t, state.Plan.Internal.LeftoversDeleted)
	require.True(t, f.exists(t, "Secret", "applications-rp-spiffe"))
	require.True(t, f.exists(t, "ConfigMap", "radius-mtls-ca"))
	require.False(t, f.exists(t, "Certificate", providerInternalRoot))
	require.NoError(t, f.w.store.kube.CoreV1().Pods(f.w.store.namespace).Delete(t.Context(), "ucp-0", metav1.DeleteOptions{}))

	f.observe = func(o LoadedTrustObservation) LoadedTrustObservation {
		o.Consumers[2].Report.Authorities = append(o.Consumers[2].Report.Authorities, loadedObservation("staged-ca").Consumers[0].Report.Authorities...)
		return o
	}
	require.ErrorContains(t, f.stalled(t, f.executor.recover), "reports Radius trust")
	require.Equal(t, providerRecovering, f.journal(t).Phase)
	f.observe = nil
	require.NoError(t, f.executor.recover(t.Context()))
	require.Equal(t, providerReverted, f.journal(t).Phase)
	require.True(t, f.exists(t, "Secret", "applications-rp-spiffe"), "a leftover is never deleted before the drain finishes")
}

// Recovery finds staged objects by this transition's intent when a crash lost their
// pins, and never deletes an object another transition created.
func TestProviderTransitionCleanupByIntent(t *testing.T) {
	t.Parallel()
	f := newExternalRunFixture(t)
	f.issue = false
	require.Error(t, f.runStalled(t, f.request()))
	state := f.journal(t)
	id := state.Plan.ID
	stage := *state.Plan.Internal
	stage.Root, stage.RootCreated = nil, 0
	require.NoError(t, f.executor.withOperation(t.Context(), func(ctx context.Context) error {
		f.executor.state.Plan.Internal = &stage
		return f.executor.cleanupInternal(ctx)
	}))
	require.False(t, f.exists(t, "Certificate", providerInternalRoot))

	// An unpinned root of another transition is left alone.
	f2 := newExternalRunFixture(t)
	f2.issue = false
	require.Error(t, f2.runStalled(t, f2.request()))
	require.NoError(t, f2.executor.withOperation(t.Context(), func(ctx context.Context) error {
		f2.executor.state.Plan.ID = id
		f2.executor.state.Plan.Internal = &providerInternalStage{}
		return f2.executor.cleanupInternal(ctx)
	}))
	require.True(t, f2.exists(t, "Certificate", providerInternalRoot))
}

// A root found only by intent is pinned before it is deleted, so a recovery that fails
// afterwards still removes what that root issued on the next attempt.
func TestProviderTransitionCleanupPinsDiscoveredRoot(t *testing.T) {
	t.Parallel()
	f := newExternalRunFixture(t)
	f.issue = false
	require.Error(t, f.runStalled(t, f.request()))
	root := f.journal(t).Plan.Internal.Root
	require.NotNil(t, root)
	require.NoError(t, f.executor.withOperation(t.Context(), func(ctx context.Context) error {
		stage := *f.executor.state.Plan.Internal
		stage.Root, stage.RootCreated = nil, 0
		return f.executor.saveStage(ctx, &stage)
	}))
	kube := f.w.store.kube.(*kubefake.Clientset)
	partial := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: providerInternalRoot + "-partial", Namespace: f.w.store.namespace, UID: "partial",
		OwnerReferences: []metav1.OwnerReference{{Kind: "Certificate", Name: providerInternalRoot, UID: root.UID}}}}
	_, err := kube.CoreV1().Secrets(f.w.store.namespace).Create(t.Context(), partial, metav1.CreateOptions{})
	require.NoError(t, err)
	failList := true
	kube.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failList, nil, errors.New("list interrupted")
	})
	cleanup := func() error {
		return f.executor.withOperation(t.Context(), f.executor.cleanupInternal)
	}
	require.ErrorContains(t, cleanup(), "list interrupted")
	require.False(t, f.exists(t, "Certificate", providerInternalRoot))
	stage := f.journal(t).Plan.Internal
	require.Equal(t, root, stage.Root, "the discovered root is checkpointed before deletion")
	require.Positive(t, stage.RootCreated)

	failList = false
	require.NoError(t, cleanup())
	require.False(t, f.exists(t, "Secret", partial.Name), "the retry removes what the deleted root issued")
}

// Material that only looks staged is never accepted, deleted, or applied.
func TestProviderTransitionStagedMaterialGuards(t *testing.T) {
	t.Parallel()
	foreignSecret := func(edit func(*corev1.Secret)) func(*testing.T, *externalRunFixture) {
		return func(t *testing.T, f *externalRunFixture) {
			f.issue = false
			require.Error(t, f.runStalled(t, f.request()))
			secret := issuedTestCASecret(t, f.w.store, providerInternalRoot, "")
			secret.UID, secret.ResourceVersion = "", ""
			secret.Annotations["radapp.io/release-name"], secret.Annotations["radapp.io/release-namespace"] = f.w.store.release, f.w.store.namespace
			edit(secret)
			_, err := f.w.store.kube.CoreV1().Secrets(f.w.store.namespace).Create(t.Context(), secret, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, f.executor.recover(t.Context()))
			require.True(t, f.exists(t, "Secret", providerInternalRoot), "recovery must keep a Secret it cannot prove it staged")
		}
	}
	// adopted gives the leftover an owner on the given call of verb, as a controller
	// adopting it would; delete enforces resourceVersion preconditions like the API server.
	adopted := func(verb string, call int) func(*testing.T, *externalRunFixture) {
		return func(t *testing.T, f *externalRunFixture) {
			f.leftover(t, "ucp-spiffe")
			kube := f.w.store.kube.(*kubefake.Clientset)
			secrets, calls := corev1.SchemeGroupVersion.WithResource("secrets"), 0
			kube.PrependReactor(verb, "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				name := action.(interface{ GetName() string }).GetName()
				if name != "ucp-spiffe" {
					return false, nil, nil
				}
				if calls++; calls == call {
					object, err := kube.Tracker().Get(secrets, f.w.store.namespace, name)
					require.NoError(t, err)
					secret := object.(*corev1.Secret)
					secret.OwnerReferences, secret.ResourceVersion = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "adopter", UID: "adopter"}}, "adopted"
					require.NoError(t, kube.Tracker().Update(secrets, secret, f.w.store.namespace))
				}
				if deletion, ok := action.(k8stesting.DeleteAction); ok {
					object, err := kube.Tracker().Get(secrets, f.w.store.namespace, name)
					require.NoError(t, err)
					if version := deletion.GetDeleteOptions().Preconditions.ResourceVersion; version != nil && *version != object.(*corev1.Secret).ResourceVersion {
						return true, nil, apierrors.NewConflict(secrets.GroupResource(), name, errors.New("resourceVersion precondition failed"))
					}
				}
				return false, nil, nil
			})
			require.ErrorContains(t, f.executor.run(t.Context(), f.request()), "Secret ucp-spiffe changed ownership")
			require.True(t, f.exists(t, "Secret", "ucp-spiffe"), "an adopted leftover is never deleted")
			require.Zero(t, f.applied)
		}
	}
	for _, tt := range []struct {
		name string
		run  func(*testing.T, *externalRunFixture)
	}{
		{name: "leftover adopted before its final read", run: adopted("get", 2)},
		{name: "leftover adopted between read and delete", run: adopted("delete", 1)},
		{name: "APIService recreated during observation", run: func(t *testing.T, f *externalRunFixture) {
			f.changeAPIServiceWhileLoaded(t, func(t *testing.T, client dynamic.ResourceInterface, api *unstructured.Unstructured) {
				require.NoError(t, client.Delete(t.Context(), radiusAPIService, metav1.DeleteOptions{}))
				api.SetUID("recreated")
				_, err := client.Create(t.Context(), api, metav1.CreateOptions{})
				require.NoError(t, err)
			})
			require.Error(t, f.runStalled(t, f.request()))
			require.Equal(t, providerVerifying, f.journal(t).Phase)
		}},
		{name: "APIService spec changed during observation", run: func(t *testing.T, f *externalRunFixture) {
			f.changeAPIServiceWhileLoaded(t, func(t *testing.T, client dynamic.ResourceInterface, api *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(api.Object, "other", "spec", "service", "name"))
				_, err := client.Update(t.Context(), api, metav1.UpdateOptions{})
				require.NoError(t, err)
			})
			require.Error(t, f.runStalled(t, f.request()))
			require.Equal(t, providerVerifying, f.journal(t).Phase)
		}},
		{name: "foreign release Secret survives recovery", run: foreignSecret(func(s *corev1.Secret) { s.Annotations["radapp.io/release-name"] = "other" })},
		{name: "foreign owned Secret survives recovery", run: foreignSecret(func(s *corev1.Secret) {
			s.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other"}}
		})},
		{name: "pod restarted during issuance", run: func(t *testing.T, f *externalRunFixture) {
			kube := f.w.store.kube.(*kubefake.Clientset)
			f.w.store.dynamic.(interface {
				PrependReactor(string, string, k8stesting.ReactionFunc)
			}).PrependReactor("create", "certificates", func(k8stesting.Action) (bool, runtime.Object, error) {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ucp-0", Namespace: f.w.store.namespace, Labels: map[string]string{"app.kubernetes.io/name": "ucp"}}}
				require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("pods"), pod, f.w.store.namespace))
				return false, nil, nil
			})
			require.ErrorContains(t, f.executor.run(t.Context(), f.request()), "ucp still has 1 pods")
			require.Equal(t, providerStopping, f.journal(t).Phase)
			require.Zero(t, f.applied)
		}},
		{name: "staged CA replaced before apply", run: func(t *testing.T, f *externalRunFixture) {
			apply := f.executor.apply
			f.executor.apply = func(context.Context, func(context.Context) error) (int, error) { return 0, errors.New("interrupted") }
			require.ErrorContains(t, f.executor.run(t.Context(), f.request()), "interrupted")
			require.Equal(t, providerApplying, f.journal(t).Phase)
			secret, err := f.w.store.kube.CoreV1().Secrets(f.w.store.namespace).Get(t.Context(), providerInternalRoot, metav1.GetOptions{})
			require.NoError(t, err)
			secret.Data = issuedTestCASecret(t, f.w.store, providerInternalRoot, secret.UID).Data
			_, err = f.w.store.kube.CoreV1().Secrets(f.w.store.namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.executor.apply = apply
			require.ErrorContains(t, f.executor.run(t.Context(), f.request()), "staged internal CA changed")
			require.Zero(t, f.applied)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t, newExternalRunFixture(t))
		})
	}
}

// changeAPIServiceWhileLoaded applies change once, inside the first radius-target observation.
func (f *externalRunFixture) changeAPIServiceWhileLoaded(t *testing.T, change func(*testing.T, dynamic.ResourceInterface, *unstructured.Unstructured)) {
	loaded, changed := f.loaded, false
	f.loaded = func(ctx context.Context) ([]string, error) {
		if f.installed == authz.TLSProviderRadius && !changed {
			changed = true
			client := f.w.store.dynamic.Resource(apiServiceResource)
			api, err := client.Get(ctx, radiusAPIService, metav1.GetOptions{})
			require.NoError(t, err)
			change(t, client, api)
		}
		return loaded(ctx)
	}
}

func TestStagedCADigestRequiresSelfSignedKeyPair(t *testing.T) {
	t.Parallel()
	parent, parentKey, parentCA := testSigningCA(t, nil, nil, nil, nil)
	_, otherKey, _ := testSigningCA(t, nil, nil, nil, nil)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	parentSigner, err := x509.ParsePKCS8PrivateKey(pemBytes(t, parentKey))
	require.NoError(t, err)
	chained, chainedKey, _ := testSigningCA(t, key, func(c *x509.Certificate) { c.Subject.CommonName = "intermediate" }, parentCA, parentSigner.(crypto.Signer))
	for name, pair := range map[string][2][]byte{
		"self-signed":     {parent, parentKey},
		"mismatched key":  {parent, otherKey},
		"not self-signed": {chained, chainedKey},
	} {
		secret := caTLSSecret(providerInternalRoot, pair[0], pair[1])
		secret.Data[caCertificateKey] = pair[0]
		_, err := stagedCADigest(secret)
		if name == "self-signed" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "signed by the key", name)
		}
	}
}

func pemBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(data)
	require.NotNil(t, block)
	return block.Bytes
}

// externalLifecycleFixture is a selfSigned lifecycle that an earlier radius->external
// transition rewrote. It returns the rewrite's transition ID.
func externalLifecycleFixture(t *testing.T) (*certificateExecutionWriter, string) {
	t.Helper()
	w := completedLifecycleFixture(t)
	store := w.store
	// The rewritten journal holds only aggregation; record it as selfSigned, as an
	// installation that rotated its selfSigned CA and then switched provider would.
	journal, state := storedCAJournal(t, store)
	state.Mode = "selfSigned"
	data, err := json.Marshal(state)
	require.NoError(t, err)
	journal.Data[rotationJournalKey] = string(data)
	_, err = store.kube.CoreV1().ConfigMaps(store.namespace).Update(t.Context(), journal, metav1.UpdateOptions{})
	require.NoError(t, err)
	for _, kind := range []string{"Secret", "ConfigMap"} {
		var object metav1.Object
		if kind == "Secret" {
			object, err = store.kube.CoreV1().Secrets(store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
		} else {
			object, err = store.kube.CoreV1().ConfigMaps(store.namespace).Get(t.Context(), "radius-mtls-ca", metav1.GetOptions{})
		}
		require.NoError(t, err)
		annotations := object.GetAnnotations()
		annotations["radius.io/certificate-mode"] = "selfSigned"
		object.SetAnnotations(annotations)
		if kind == "Secret" {
			_, err = store.kube.CoreV1().Secrets(store.namespace).Update(t.Context(), object.(*corev1.Secret), metav1.UpdateOptions{})
		} else {
			_, err = store.kube.CoreV1().ConfigMaps(store.namespace).Update(t.Context(), object.(*corev1.ConfigMap), metav1.UpdateOptions{})
		}
		require.NoError(t, err)
	}
	id := uuid.NewString()
	require.NoError(t, store.rewriteCAJournal(t.Context(), id, caRewritePin(t, w), nil))
	return w, id
}

// stageRadiusCA creates the signer and issuer stageInternal would leave behind.
func stageRadiusCA(t *testing.T, store *rotationStore) providerInternalStage {
	t.Helper()
	ca, key, certificate := testSigningCA(t, nil, nil, nil, nil)
	secret := caTLSSecret(providerInternalRoot, ca, key)
	secret.Data[caCertificateKey] = ca
	secret, err := store.kube.CoreV1().Secrets(store.namespace).Create(t.Context(), secret, metav1.CreateOptions{})
	require.NoError(t, err)
	issuer, err := store.dynamic.Resource(rotationIssuerResource).Namespace(store.namespace).Create(t.Context(), &unstructured.Unstructured{
		Object: map[string]any{"apiVersion": "cert-manager.io/v1", "kind": "Issuer",
			"metadata": map[string]any{"name": providerInternalIssuer, "namespace": store.namespace},
			"spec":     map[string]any{"ca": map[string]any{"secretName": providerInternalRoot}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	return providerInternalStage{
		Secret:   &providerObjectPin{Kind: "Secret", Name: providerInternalRoot, UID: secret.UID},
		CASHA256: fmt.Sprintf("%x", sha256.Sum256(certificate.Raw)),
		Issuer:   &providerObjectPin{Kind: "Issuer", Name: providerInternalIssuer, UID: issuer.GetUID()},
	}
}

func TestCAJournalRewriteForRadiusProvider(t *testing.T) {
	t.Parallel()
	w, id := externalLifecycleFixture(t)
	store := w.store
	before, err := store.aggregationTransitionSnapshot(t.Context())
	require.NoError(t, err)
	// Clearing ProviderHistory from the CA journal keeps the audit trail: the
	// transition plan holds it before any write.
	executor := &providerTransitionExecutor{impl: &Impl{}, store: store, timeout: time.Second}
	plan := providerTransitionPlan{Source: "external", Target: "radius", Aggregation: before}
	require.NoError(t, executor.withOperation(t.Context(), func(ctx context.Context) error { return executor.beginInternal(ctx, &plan) }))
	require.Equal(t, id, plan.Internal.PriorHistory.TransitionID)
	require.Equal(t, w.state.Planes["internal"], plan.Internal.PriorHistory.PriorPlanes["internal"])
	stage := stageRadiusCA(t, store)
	pin := caRewritePin(t, w)

	require.NoError(t, store.rewriteCAJournal(t.Context(), "", pin, &stage))
	journal, state := storedCAJournal(t, store)
	require.Equal(t, pin.JournalUID, journal.UID)
	require.Equal(t, "radius", state.Provider)
	require.Nil(t, state.ProviderHistory, "the transition plan keeps the history")
	internal := state.Planes["internal"]
	require.False(t, internal.Affected)
	require.Equal(t, stage.Secret.UID, internal.Signer.UID)
	require.Equal(t, stage.CASHA256, internal.Signer.SHA256)
	require.Equal(t, stage.Issuer.UID, internal.TargetIssuer.UID)
	require.Equal(t, "Secret", internal.Source.Kind)
	require.Equal(t, w.state.Planes["aggregation"].NewCA, state.Planes["aggregation"].NewCA)
	require.NoError(t, store.checkCertificateLifecycleRecovery(t.Context(), journal))
	after, err := store.aggregationTransitionSnapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, before.JournalUID, after.JournalUID)
	current, err := store.currentInternalCA(t.Context())
	require.NoError(t, err)
	require.Equal(t, stage.CASHA256, current, "the radius chart reads the staged CA")

	// Idempotent for the same staged signer; any other signer is refused.
	require.NoError(t, store.rewriteCAJournal(t.Context(), "", pin, &stage))
	other := stage
	other.Secret = &providerObjectPin{Kind: "Secret", Name: providerInternalRoot, UID: "other"}
	require.ErrorContains(t, store.rewriteCAJournal(t.Context(), "", pin, &other), "another provider transition")
}

func TestCAJournalRewriteForRadiusRequiresStagedIdentity(t *testing.T) {
	t.Parallel()
	// Journal pin mismatches share TestCAJournalRewriteRequiresItsPin's checks.
	for name, edit := range map[string]func(*providerInternalStage){
		"replaced issuer": func(s *providerInternalStage) { s.Issuer.UID = "other" },
		"replaced signer": func(s *providerInternalStage) { s.CASHA256 = strings.Repeat("0", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, _ := externalLifecycleFixture(t)
			stage, pin := stageRadiusCA(t, w.store), caRewritePin(t, w)
			edit(&stage)
			require.Error(t, w.store.rewriteCAJournal(t.Context(), "", pin, &stage))
			_, state := storedCAJournal(t, w.store)
			require.Equal(t, "external", state.Provider, "a refused rewrite changes nothing")
		})
	}
}
