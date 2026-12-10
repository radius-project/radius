// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	namespaceUID = "00000000-0000-4000-8000-000000000001"
	sourceUID    = "00000000-0000-4000-8000-000000000002"
	ownerUID     = "00000000-0000-4000-8000-000000000003"
)

func sourceFixture(t *testing.T) (*SourceVerifier, client.Client, model.ObjectKey) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "radapp.io", Version: "v1alpha3"},
		{Group: "source.toolkit.fluxcd.io", Version: "v1"},
	})
	mapper.Add(schema.GroupVersionKind{Group: "radapp.io", Version: "v1alpha3", Kind: "DeploymentTemplate"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "GitRepository"}, meta.RESTScopeNamespace)
	source := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "radapp.io/v1alpha3", "kind": "DeploymentTemplate",
		"spec": map[string]any{"template": "original"},
	}}
	source.SetNamespace("team-a")
	source.SetName("app")
	source.SetUID(sourceUID)
	source.SetResourceVersion("1")
	source.SetGeneration(1)
	source.SetOwnerReferences([]metav1.OwnerReference{{
		// Owner identity must not depend on the served API version.
		APIVersion: "source.toolkit.fluxcd.io/v1beta2", Kind: "GitRepository", Name: "repo", UID: ownerUID,
	}})
	owner := &unstructured.Unstructured{}
	owner.SetGroupVersionKind(schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "GitRepository"})
	owner.SetNamespace("team-a")
	owner.SetName("repo")
	owner.SetUID(ownerUID)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a", UID: namespaceUID}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(namespace, source, owner).Build()
	return &SourceVerifier{clusterID: "cluster-a", reader: c, mapper: mapper}, c, model.ObjectKey{
		Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: "team-a", Name: "app", UID: sourceUID,
	}
}

func changeSource(t *testing.T, v *SourceVerifier, c client.Client, prov *model.Provenance, change string) {
	t.Helper()
	source, err := v.readObject(t.Context(), prov.Source)
	require.NoError(t, err)
	var changed client.Object = source
	switch change {
	case "cluster":
		prov.ClusterID = "cluster-b"
	case "namespace UID", "missing namespace":
		ns := &corev1.Namespace{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: prov.Namespace.Name}, ns))
		ns.UID, changed = ownerUID, ns
	case "source UID":
		source.SetUID(ownerUID)
	case "owner UID", "missing owner", "added owner":
		owner, err := v.readObject(t.Context(), prov.Owners[0])
		require.NoError(t, err)
		owner.SetUID(sourceUID)
		if change == "added owner" {
			owner.SetUID(ownerUID)
			owner.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "radapp.io/v1alpha3", Kind: prov.Source.Kind, Name: prov.Source.Name, UID: types.UID(prov.Source.UID)}})
		}
		changed = owner
	case "removed owner":
		source.SetOwnerReferences(nil)
	case "spec":
		source.Object["spec"] = map[string]any{"template": "edited"}
	case "generation":
		source.SetGeneration(2)
	case "omitted owners":
		prov.Owners = nil
	case "missing provenance":
		*prov = model.Provenance{}
	case "unknown new owner type":
		refs := source.GetOwnerReferences()
		refs[0].Kind = "Unknown"
		source.SetOwnerReferences(refs)
	case "missing snapshot":
		prov.Snapshot = nil
	case "missing digest":
		prov.Snapshot.SpecDigest = ""
	case "missing generation":
		prov.Snapshot.Generation = 0
	}
	if change == "missing namespace" || change == "missing source" || change == "missing owner" {
		require.NoError(t, c.Delete(t.Context(), changed))
	} else {
		require.NoError(t, c.Update(t.Context(), changed))
	}
}

func TestSourceVerifierCaptureAndVerify(t *testing.T) {
	t.Parallel()
	v, c, key := sourceFixture(t)
	prov, err := v.CaptureSource(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, "cluster-a", prov.ClusterID)
	require.Equal(t, model.NamespaceKey{Name: "team-a", UID: namespaceUID}, prov.Namespace)
	require.Equal(t, key, prov.Source)
	require.Equal(t, []model.ObjectKey{{
		Group: "source.toolkit.fluxcd.io", Kind: "GitRepository", Namespace: "team-a", Name: "repo", UID: ownerUID,
	}}, prov.Owners)
	require.NotNil(t, prov.Snapshot)
	require.NoError(t, v.VerifySource(t.Context(), prov))
	prov.Audit = &model.SourceAudit{GitURL: "https://untrusted.example/repo", Revision: "not-an-identity"}
	require.NoError(t, v.VerifySource(t.Context(), prov), "audit metadata grants no authority")
	object, err := v.readObject(t.Context(), key)
	require.NoError(t, err)
	object.Object["status"] = map[string]any{"outputResources": []any{"forged-output-id"}}
	require.NoError(t, c.Update(t.Context(), object))
	require.NoError(t, v.VerifySource(t.Context(), prov), "editable status is not a source input or authority")
	prov.Snapshot.ResourceVersion = "outdated"
	require.ErrorIs(t, v.VerifySource(t.Context(), prov), model.ErrSourceChanged)
	prov.Snapshot.ResourceVersion = ""
	delete(object.Object, "spec")
	require.NoError(t, c.Update(t.Context(), object))
	err = v.VerifySource(t.Context(), prov)
	require.ErrorIs(t, err, model.ErrSourceChanged)
	require.NotErrorIs(t, err, ErrInvalidDeploymentInputs, "removal after capture is not an initial input error")
}

func TestSourceVerifierUsesLiveAPIReads(t *testing.T) {
	t.Parallel()
	var namespaceReads, sourceReads atomic.Int32
	var sourceRecreated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var response any
		switch r.URL.Path {
		case "/api":
			response = map[string]any{"kind": "APIVersions", "apiVersion": "v1", "versions": []string{"v1"}}
		case "/apis":
			response = map[string]any{"kind": "APIGroupList", "apiVersion": "v1", "groups": []any{
				map[string]any{"name": "radapp.io", "versions": []any{map[string]string{"groupVersion": "radapp.io/v1alpha3", "version": "v1alpha3"}}, "preferredVersion": map[string]string{"groupVersion": "radapp.io/v1alpha3", "version": "v1alpha3"}},
			}}
		case "/api/v1":
			response = map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": "v1", "resources": []any{
				map[string]any{"name": "namespaces", "kind": "Namespace", "namespaced": false, "verbs": []string{"get"}},
			}}
		case "/apis/radapp.io/v1alpha3":
			response = map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": "radapp.io/v1alpha3", "resources": []any{
				map[string]any{"name": "deploymenttemplates", "kind": "DeploymentTemplate", "namespaced": true, "verbs": []string{"get"}},
			}}
		case "/api/v1/namespaces/team-a":
			namespaceReads.Add(1)
			response = map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]any{"name": "team-a", "uid": namespaceUID}}
		case "/apis/radapp.io/v1alpha3/namespaces/team-a/deploymenttemplates/app":
			sourceReads.Add(1)
			uid := sourceUID
			if sourceRecreated.Load() {
				uid = ownerUID
			}
			response = map[string]any{"kind": "DeploymentTemplate", "apiVersion": "radapp.io/v1alpha3",
				"metadata": map[string]any{"name": "app", "namespace": "team-a", "uid": uid, "generation": 1},
				"spec": map[string]any{
					"template":       `{"resources":[]}`,
					"providerConfig": `{"deployments":{"value":{"scope":"` + deploymentScope + `"}}}`,
				},
			}
		default:
			t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("unexpected Kubernetes method: %s", r.Method)
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode Kubernetes response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	v, err := NewSourceVerifier("cluster-a", &rest.Config{Host: server.URL})
	require.NoError(t, err)
	key := model.ObjectKey{Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: "team-a", Name: "app", UID: sourceUID}
	prov, err := v.CaptureSource(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, v.VerifySource(t.Context(), prov))
	input, err := v.LoadDeploymentInputs(t.Context(), prov)
	require.NoError(t, err)
	require.Equal(t, deploymentScope, input.Scope)
	require.GreaterOrEqual(t, namespaceReads.Load(), int32(2))
	require.GreaterOrEqual(t, sourceReads.Load(), int32(5), "verification and input loading must bypass informer caches")
	sourceRecreated.Store(true)
	require.ErrorIs(t, v.VerifySource(t.Context(), prov), model.ErrSourceChanged)
}

func TestNewSourceVerifierRequiresTrustedConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cluster string
		config  *rest.Config
	}{{"", &rest.Config{}}, {"cluster-a", nil}, {"cluster-a", &rest.Config{Host: "://invalid"}}} {
		_, err := NewSourceVerifier(tc.cluster, tc.config)
		require.Error(t, err)
	}
}

func TestSourceVerifierRejectsChangedSource(t *testing.T) {
	t.Parallel()
	for _, change := range []string{
		"cluster", "namespace UID", "missing namespace", "source UID", "missing source",
		"owner UID", "missing owner", "removed owner", "added owner", "spec", "generation",
		"omitted owners", "missing provenance", "unknown new owner type", "API unavailable",
		"invalid namespace UID", "missing spec", "unhashable spec", "multiple owners",
		"malformed owner API", "unknown owner type", "owner cycle", "owner limit",
		"invalid owner UID", "owner scope", "owner unavailable", "owner namespace",
		"source scope", "source type", "resource version unavailable",
	} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			v, c, key := sourceFixture(t)
			prov, err := v.CaptureSource(t.Context(), key)
			require.NoError(t, err)
			source, err := v.readObject(t.Context(), key)
			require.NoError(t, err)
			refs := source.GetOwnerReferences()
			unavailable := errors.New("source API unavailable")
			switch change {
			case "API unavailable":
				v.reader = failingReader{err: unavailable}
			case "invalid namespace UID":
				ns := &corev1.Namespace{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: key.Namespace}, ns))
				ns.UID = "invalid"
				require.NoError(t, c.Update(t.Context(), ns))
			case "missing spec", "unhashable spec":
				v.reader = &deploymentReadGuard{Reader: c, onSource: func(_ int, object *unstructured.Unstructured) {
					delete(object.Object, "spec")
					if change == "unhashable spec" {
						object.Object["spec"] = func() {}
					}
				}}
			case "multiple owners":
				source.SetOwnerReferences(append(refs, refs[0]))
			case "malformed owner API":
				refs[0].APIVersion = "invalid/version/extra"
				source.SetOwnerReferences(refs)
			case "unknown owner type":
				refs[0].Kind = "Unknown"
				source.SetOwnerReferences(refs)
			case "owner cycle":
				refs[0].UID = sourceUID
				source.SetOwnerReferences(refs)
			case "owner limit":
				for i := 0; i <= model.MaxOwnerChain; i++ {
					next := &unstructured.Unstructured{}
					next.SetGroupVersionKind(schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "GitRepository"})
					next.SetNamespace(key.Namespace)
					next.SetName(fmt.Sprintf("owner-%d", i))
					next.SetUID(types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", i+10)))
					require.NoError(t, c.Create(t.Context(), next))
					source.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: next.GetAPIVersion(), Kind: next.GetKind(), Name: next.GetName(), UID: next.GetUID()}})
					require.NoError(t, c.Update(t.Context(), source))
					source = next
				}
			case "invalid owner UID":
				owner, err := v.readObject(t.Context(), prov.Owners[0])
				require.NoError(t, err)
				owner.SetUID("invalid")
				require.NoError(t, c.Update(t.Context(), owner))
				refs[0].UID = owner.GetUID()
				source.SetOwnerReferences(refs)
			case "owner scope":
				owner, err := v.readObject(t.Context(), prov.Owners[0])
				require.NoError(t, err)
				v.mapper.(*meta.DefaultRESTMapper).Add(owner.GroupVersionKind(), meta.RESTScopeRoot)
				owner.SetNamespace("")
				owner.SetResourceVersion("")
				owner.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: source.GetAPIVersion(), Kind: key.Kind, Name: key.Name, UID: sourceUID}})
				require.NoError(t, c.Create(t.Context(), owner))
			case "owner unavailable":
				v.reader = &deploymentReadGuard{Reader: c, onSource: func(_ int, _ *unstructured.Unstructured) {
					v.reader = failingReader{err: unavailable}
				}}
			case "owner namespace":
				prov.Owners[0].Namespace = ""
			case "source scope":
				key.Namespace = ""
			case "source type":
				key.Kind = "Unknown"
			case "resource version unavailable":
				prov.Snapshot.ResourceVersion = "1"
				v.reader = &deploymentReadGuard{Reader: c, failOn: 2, err: unavailable}
			default:
				changeSource(t, v, c, &prov, change)
				require.ErrorIs(t, v.VerifySource(t.Context(), prov), model.ErrSourceChanged)
				return
			}
			require.NoError(t, c.Update(t.Context(), source))
			switch change {
			case "owner namespace", "resource version unavailable", "API unavailable":
				err = v.VerifySource(t.Context(), prov)
			case "source scope", "source type":
				_, err = v.readObject(t.Context(), key)
			default:
				_, err = v.CaptureSource(t.Context(), key)
			}
			require.Error(t, err)
			switch change {
			case "owner unavailable", "resource version unavailable", "API unavailable":
				require.ErrorIs(t, err, unavailable)
				require.NotErrorIs(t, err, model.ErrSourceChanged)
			case "missing spec":
				require.ErrorIs(t, err, ErrInvalidDeploymentInputs)
				require.NotErrorIs(t, err, model.ErrSourceChanged)
			case "unknown owner type", "source type", "unhashable spec":
				require.NotErrorIs(t, err, model.ErrSourceChanged)
			default:
				require.ErrorIs(t, err, model.ErrSourceChanged)
			}
		})
	}
}

type failingReader struct{ err error }

func (r failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func (r failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return r.err
}

func TestSourceVerifierNamespaceKey(t *testing.T) {
	t.Parallel()
	v, c, _ := sourceFixture(t)
	key, err := v.NamespaceKey(t.Context(), "team-a")
	require.NoError(t, err)
	require.Equal(t, model.NamespaceKey{Name: "team-a", UID: namespaceUID}, key)

	_, err = v.NamespaceKey(t.Context(), "missing")
	require.True(t, apierrors.IsNotFound(err))

	require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "no-uid"}}))
	_, err = v.NamespaceKey(t.Context(), "no-uid")
	require.ErrorContains(t, err, "has no valid identity")

	unavailable := errors.New("kubernetes unavailable")
	v.reader = failingReader{err: unavailable}
	_, err = v.NamespaceKey(t.Context(), "team-a")
	require.ErrorIs(t, err, unavailable)
	require.False(t, apierrors.IsNotFound(err))
}
