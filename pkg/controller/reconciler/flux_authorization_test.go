// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/filesystem"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const c3FluxConfig = "config:\n- name: main.bicep\n  namespace: team-a\n  resourceGroup: rg-a\n"

func TestC3FluxEmptyDerivedGroup(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		r := &FluxController{Authorization: c3Authorization(t, mode)}
		require.NotPanics(t, func() {
			err := r.preflightFluxConfig(t.Context(), c3FluxRepository(), []ConfigEntry{{Name: ".bicep", Namespace: "team-a"}})
			require.ErrorContains(t, err, "resource group")
		})
	}
}

func TestC3FluxForeignCollisionEventsAreIndistinguishable(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		var expected []string
		for _, exists := range []bool{false, true} {
			recorder := record.NewFakeRecorder(20)
			r, repo := c3FluxFixture(t, mode, "")
			r.EventRecorder = recorder
			if exists {
				foreign := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-b", Name: "private.bicep"}, "{}", "{}", nil)
				require.NoError(t, r.Client.Create(t.Context(), foreign))
			}
			err := r.createOrUpdateDeploymentTemplate(t.Context(), "private.bicep", "team-b", "{}", "{}", nil, nil, repo, "namespace-uid")
			require.NoError(t, err)
			events := drainC3Events(recorder)
			if !exists {
				expected = events
			} else {
				require.Equal(t, expected, events)
			}
		}
	}
}

func TestC3FluxNamespaceReplacementDoesNotRebind(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "main.bicep"}, "old", "{}", nil)
		repo := c3FluxRepository()
		template.Spec.Repository = repo.Name
		bindFluxSource(template, repo, "namespace-uid")
		r, repo := c3FluxFixture(t, mode, c3FluxConfig, template)
		r.Bicep = c3BuildOK(t)
		reads := 0
		r.SourceReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
				err := c.Get(ctx, key, object, opts...)
				if ns, ok := object.(*corev1.Namespace); ok && err == nil {
					reads++
					if reads > 1 {
						ns.UID = "replacement-namespace"
					}
				}
				return err
			},
		})
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
		require.NoError(t, err)
		require.NoError(t, r.Client.Get(t.Context(), client.ObjectKeyFromObject(template), template))
		require.Equal(t, "namespace-uid", template.Annotations[sourceNamespaceUIDAnnotation])
	}
}

func TestC3FluxContinuityUnavailable(t *testing.T) {
	repo := c3FluxRepository()
	r := &FluxController{Authorization: c3Authorization(t, authz.ModeEnforce)}
	_, err := r.verifyFluxContinuity(t.Context(), repo, "captured")
	require.Error(t, err)
}

func c3FluxClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(c3Client(t).Scheme()).WithObjects(objects...).
		WithIndex(&radappiov1alpha3.DeploymentTemplate{}, deploymentTemplateRepositoryField, deploymentTemplateRepositoryIndexer).Build()
}

func c3BuildOK(t *testing.T) *bicep.MockInterface {
	t.Helper()
	compiler := bicep.NewMockInterface(gomock.NewController(t))
	compiler.EXPECT().Call("build", gomock.Any(), "--outfile", gomock.Any()).
		DoAndReturn(func(args ...string) ([]byte, error) {
			return nil, os.WriteFile(args[3], []byte(`{"resources":[]}`), 0600)
		})
	return compiler
}

func c3FluxRepository() *sourcev1.GitRepository {
	return &sourcev1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "team-a", UID: c3UID},
		Status: sourcev1.GitRepositoryStatus{Artifact: &fluxmeta.Artifact{
			URL: "https://not-fetched.example", Revision: "revision",
		}},
	}
}

func c3FluxFixture(t *testing.T, mode authz.Mode, config string, objects ...client.Object) (*FluxController, *sourcev1.GitRepository) {
	t.Helper()
	repo := c3FluxRepository()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: repo.Namespace, UID: "namespace-uid"}}
	c := c3FluxClient(t, append(objects, repo, ns)...)
	return &FluxController{Client: c, SourceReader: c, Authorization: c3Authorization(t, mode),
		FileSystem: filesystem.NewOSFS(), ArchiveFetcher: c3Archive{config: config}}, repo
}

func TestC3FluxForeignPolicyDoesNotChangeTenantEvents(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		var expected []string
		for _, mapped := range []bool{false, true} {
			repo := c3FluxRepository()
			recorder := record.NewFakeRecorder(10)
			r := &FluxController{Authorization: c3Authorization(t, mode), EventRecorder: recorder}
			if mapped {
				var err error
				r.Authorization.Policy, err = authz.NewNamespacePolicy(authz.NamespaceMappings{"team-b": {Revision: 1, ResourceGroups: []string{c3Group}}})
				require.NoError(t, err)
			}
			require.NoError(t, r.preflightFluxConfig(t.Context(), repo, []ConfigEntry{{Name: "main.bicep", Namespace: "team-b", ResourceGroup: "rg-a"}}))
			events := drainC3Events(recorder)
			if !mapped {
				expected = events
			} else {
				require.Equal(t, expected, events, "foreign mapping contents must not be observable")
			}
		}
	}
}

func drainC3Events(recorder *record.FakeRecorder) []string {
	var events []string
	for len(recorder.Events) > 0 {
		events = append(events, <-recorder.Events)
	}
	return events
}

func TestC3FluxForeignNamesStayOutOfTenantEvents(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		for _, configured := range []bool{false, true} {
			t.Run(string(mode)+"/configured="+boolName(configured), func(t *testing.T) {
				template := makeDeploymentTemplate(client.ObjectKey{Namespace: "private-tenant", Name: "main.bicep"}, "old", "{}", nil)
				template.Spec.Repository = "repo"
				config := "config: []\n"
				var compiler bicep.Interface
				if configured {
					config, compiler = c3FluxConfig, c3BuildOK(t)
				}
				recorder := record.NewFakeRecorder(20)
				r, repo := c3FluxFixture(t, mode, config, template)
				r.EventRecorder, r.Bicep = recorder, compiler
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
				require.NoError(t, err)
				events := strings.Join(drainC3Events(recorder), "\n")
				require.Contains(t, events, "compatibility")
				require.NotContains(t, events, template.Namespace)
				require.NotContains(t, events, template.Namespace+"/"+template.Name)
			})
		}
	}
}

func TestC3FluxConfigPreflight(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, tc := range []struct {
			name, namespace, group, code string
		}{
			{"same namespace mapped but no trusted provenance", "team-a", "rg-a", v1.CodeAuthorizationUnavailable},
			{"same namespace forbidden group", "team-a", "rg-b", v1.CodeAuthorizationFailed},
			{"cross namespace annotation is not permission", "team-b", "rg-a", v1.CodeAuthorizationFailed},
			{"control plane namespace", "radius-system", "rg-a", v1.CodeAdmissionPolicyDenied},
			{"missing policy", "team-a", "rg-a", v1.CodeAuthorizationUnavailable},
			{"default namespace and group", "", "", v1.CodeAuthorizationFailed},
		} {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				repo := c3FluxRepository()
				r := &FluxController{Authorization: c3Authorization(t, mode)}
				if tc.name == "missing policy" {
					r.Authorization.Policy = nil
				}
				// No Kubernetes writer, Bicep or archive fetcher: preflight must
				// not call any of them even for an otherwise mapped target.
				err := r.preflightFluxConfig(t.Context(), repo, []ConfigEntry{{Name: "main.bicep", Namespace: tc.namespace, ResourceGroup: tc.group}})
				if mode == authz.ModeEnforce {
					var denied *authz.DeniedError
					require.ErrorAs(t, err, &denied)
					require.Equal(t, tc.code, denied.Code)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestC3FluxLiveSourceContinuity(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, tc := range []string{"unchanged", "replaced", "ownership", "spec", "namespace missing", "unavailable"} {
			t.Run(string(mode)+"/"+tc, func(t *testing.T) {
				repo := c3FluxRepository()
				live := repo.DeepCopy()
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a", UID: "22222222-2222-4222-8222-222222222222"}}
				switch tc {
				case "replaced":
					live.UID = ns.UID
				case "ownership":
					live.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Secret", Name: "forged", UID: ns.UID}}
				case "spec":
					live.Spec.URL = "https://changed.example"
				}
				c := c3Client(t, live)
				if tc != "namespace missing" {
					require.NoError(t, c.Create(t.Context(), ns))
				}
				var reader client.Reader = c
				if tc == "unavailable" {
					reader = c3UnavailableReader{}
				}
				r := &FluxController{SourceReader: reader, Authorization: c3Authorization(t, mode)}
				uid, err := r.verifyFluxSource(t.Context(), repo)
				if tc == "unchanged" {
					require.NoError(t, err)
					require.Equal(t, string(ns.UID), uid)
				} else if mode == authz.ModeEnforce {
					require.Error(t, err)
					require.Empty(t, uid)
				} else {
					require.NoError(t, err, "compatibility modes warn, not authorize")
					require.Empty(t, uid)
				}
			})
		}
	}
}

type c3UnavailableReader struct{ client.Reader }

func (c3UnavailableReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("kubernetes unavailable")
}

func TestC3FluxBindingAndPruneIdentity(t *testing.T) {
	repo := c3FluxRepository()
	repo.Name = "same-name"
	template := &radappiov1alpha3.DeploymentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "main.bicep", Namespace: "team-a"},
		Spec:       radappiov1alpha3.DeploymentTemplateSpec{Repository: repo.Name},
	}
	bindFluxSource(template, repo, "namespace-uid")
	require.True(t, fluxSourceMatches(template, repo, "namespace-uid"))
	for _, change := range []string{"same name different namespace", "replaced source UID", "recreated namespace", "forged repository field"} {
		t.Run(change, func(t *testing.T) {
			other, dt, nsUID := repo.DeepCopy(), template.DeepCopy(), "namespace-uid"
			switch change {
			case "same name different namespace":
				other.Namespace = "team-b"
			case "replaced source UID":
				other.UID = "33333333-3333-4333-8333-333333333333"
			case "recreated namespace":
				nsUID = "another-uid"
			case "forged repository field":
				dt.Annotations = nil
			}
			require.False(t, fluxSourceMatches(dt, other, nsUID))
		})
	}
	require.True(t, fluxTemplateInConfig(template, []ConfigEntry{{Name: "main.bicep", Namespace: "team-a"}}))
	require.False(t, fluxTemplateInConfig(template, []ConfigEntry{{Name: "main.bicep", Namespace: "team-b"}}))
	// Even perfectly matching editable metadata is not permission in Enforce.
	r := &FluxController{Authorization: c3Authorization(t, authz.ModeEnforce)}
	require.ErrorContains(t, r.preflightFluxConfig(t.Context(), repo, nil), "Trusted GitOps provenance")
}

func TestC7FluxReconcileUnsupportedInEnforce(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			// A Flux-bound template removed from config: Off/DryRun prune it.
			stale := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "stale.bicep"}, "old", "{}", nil)
			stale.Spec.Repository = "repo"
			bindFluxSource(stale, c3FluxRepository(), "namespace-uid")
			r, repo := c3FluxFixture(t, mode, c3FluxConfig, stale)
			c, writer, recorder := r.Client, &c3WriteCounter{Client: r.Client}, record.NewFakeRecorder(20)
			r.Client, r.EventRecorder = writer, recorder
			if mode == authz.ModeEnforce {
				// Source verification fails, and fetch or build panics on a nil dependency.
				r.SourceReader, r.ArchiveFetcher = c3UnavailableReader{}, nil
			} else {
				r.Bicep = c3BuildOK(t)
			}

			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{}, result)
			staleErr := c.Get(t.Context(), client.ObjectKeyFromObject(stale), &radappiov1alpha3.DeploymentTemplate{})
			if mode == authz.ModeEnforce {
				require.Zero(t, writer.writes)
				require.Len(t, recorder.Events, 1)
				require.Equal(t, corev1.EventTypeWarning+" "+v1.CodeAuthorizationUnavailable+" "+fluxEnforceUnsupportedMessage, <-recorder.Events)
				require.NoError(t, staleErr, "Enforce leaves existing Flux templates to the template reconciler")
				return
			}
			require.Equal(t, 3, writer.writes, "namespace create, template create and stale prune")
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "team-a", Name: "main.bicep"}, &radappiov1alpha3.DeploymentTemplate{}))
			require.True(t, apierrors.IsNotFound(staleErr), "stale template is pruned")
		})
	}
}

func TestC3FluxMatchingForgedMetadataDoesNotAuthorizeUpdate(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			repo := c3FluxRepository()
			template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "main.bicep"}, "old", "{}", nil)
			template.Spec.Repository = repo.Name
			bindFluxSource(template, repo, "namespace-uid")
			c := c3Client(t, template)
			writer := &c3WriteCounter{Client: c}
			r := &FluxController{Client: writer, Authorization: c3Authorization(t, mode)}
			err := r.createOrUpdateDeploymentTemplate(t.Context(), template.Name, template.Namespace, "new", "{}", nil, nil, repo, "namespace-uid")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
			if mode == authz.ModeEnforce {
				require.Error(t, err)
				require.Zero(t, writer.writes)
				require.Equal(t, "old", template.Spec.Template)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, writer.writes)
				require.Equal(t, "new", template.Spec.Template)
			}
		})
	}
}

func TestC3FluxFailedContinuityPreservesBinding(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, failure := range []string{"unavailable", "replaced"} {
			for _, existing := range []bool{false, true} {
				t.Run(string(mode)+"/"+failure+"/existing="+boolName(existing), func(t *testing.T) {
					repo := c3FluxRepository()
					template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "main.bicep"}, "old", "{}", nil)
					template.Spec.Repository = repo.Name
					bindFluxSource(template, repo, "namespace-uid")
					template.Annotations["example.com/unrelated"] = "preserved"
					before := template.DeepCopy()
					c := c3Client(t)
					if existing {
						require.NoError(t, c.Create(t.Context(), template))
					}
					live := repo.DeepCopy()
					live.UID = "33333333-3333-4333-8333-333333333333"
					var reader client.Reader = c3Client(t, live, &corev1.Namespace{
						ObjectMeta: metav1.ObjectMeta{Name: repo.Namespace, UID: "namespace-uid"},
					})
					if failure == "unavailable" {
						reader = c3UnavailableReader{}
					}
					writer := &c3WriteCounter{Client: c}
					r := &FluxController{Client: writer, SourceReader: reader, Authorization: c3Authorization(t, mode)}
					uid, err := r.verifyFluxSource(t.Context(), repo)
					require.Empty(t, uid)
					if mode == authz.ModeEnforce {
						require.Error(t, err)
						require.Error(t, r.createOrUpdateDeploymentTemplate(t.Context(), template.Name, template.Namespace, "new", "{}", nil, nil, repo, uid))
						require.Zero(t, writer.writes)
						if existing {
							require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
							require.Equal(t, before.Spec, template.Spec)
							require.Equal(t, before.Annotations, template.Annotations)
						}
						return
					}
					require.NoError(t, err, "compatibility modes still continue after warning")
					require.NoError(t, r.createOrUpdateDeploymentTemplate(t.Context(), template.Name, template.Namespace, "new", "{}", nil, nil, repo, uid))
					require.Equal(t, 1, writer.writes)
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
					require.Equal(t, "new", template.Spec.Template)
					if existing {
						require.Equal(t, before.Annotations, template.Annotations, "unknown continuity must not overwrite the previous binding")
						require.True(t, fluxSourceMatches(template, repo, "namespace-uid"), "matching metadata is still not authority")
					} else {
						require.Empty(t, template.Annotations, "unknown continuity must not create a partial binding")
					}
				})
			}
		}
	}
}

func TestC3FluxReconcilePreservesBindingWhenContinuityBecomesUnavailable(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "main.bicep"}, "old", "{}", nil)
			template.Spec.Repository = "repo"
			bindFluxSource(template, c3FluxRepository(), "previous-namespace-uid")
			before := template.DeepCopy()
			r, repo := c3FluxFixture(t, mode, c3FluxConfig, template)
			reader := &c3FluxInterruptedReader{Reader: r.Client}
			compiler := bicep.NewMockInterface(gomock.NewController(t))
			compiler.EXPECT().Call("build", gomock.Any(), "--outfile", gomock.Any()).
				DoAndReturn(func(args ...string) ([]byte, error) {
					reader.unavailable = true
					return nil, os.WriteFile(args[3], []byte(`{"resources":[]}`), 0600)
				})
			r.SourceReader, r.Bicep = reader, compiler
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
			require.NoError(t, err)
			require.NoError(t, r.Client.Get(t.Context(), client.ObjectKeyFromObject(template), template))
			require.Equal(t, `{"resources":[]}`, template.Spec.Template, "legacy update still proceeds")
			require.Equal(t, before.Annotations, template.Annotations, "do not rebind using the earlier successful read")
		})
	}
}

func TestC3FluxWriteErrors(t *testing.T) {
	for _, failure := range []string{"get", "create", "update"} {
		t.Run(failure, func(t *testing.T) {
			repo := c3FluxRepository()
			c := c3Client(t)
			if failure == "update" {
				require.NoError(t, c.Create(t.Context(), makeDeploymentTemplate(client.ObjectKey{Namespace: repo.Namespace, Name: "main.bicep"}, "old", "{}", nil)))
			}
			unavailable := errors.New("Kubernetes " + failure + " unavailable")
			writer := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
					if failure == "get" {
						return unavailable
					}
					return c.Get(ctx, key, object, options...)
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return unavailable
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					return unavailable
				},
			})
			r := &FluxController{Client: writer}
			require.ErrorIs(t, r.createOrUpdateDeploymentTemplate(t.Context(), "main.bicep", repo.Namespace, "new", "{}", nil, nil, repo, "namespace-uid"), unavailable)
		})
	}
}

type c3FluxInterruptedReader struct {
	client.Reader
	unavailable bool
}

func (r *c3FluxInterruptedReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if r.unavailable {
		return errors.New("live continuity became unavailable")
	}
	return r.Reader.Get(ctx, key, object, options...)
}

type c3Archive struct{ config string }

func (a c3Archive) Fetch(_, _, dir string) error {
	if err := os.WriteFile(filepath.Join(dir, radiusConfigFileName), []byte(a.config), 0600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "main.bicep"), []byte("// fixture"), 0600)
}

type c3WriteCounter struct {
	client.Client
	writes int
}

func (c *c3WriteCounter) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	c.writes++
	return c.Client.Create(ctx, object, options...)
}

func (c *c3WriteCounter) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	c.writes++
	return c.Client.Update(ctx, object, options...)
}

func (c *c3WriteCounter) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	c.writes++
	return c.Client.Delete(ctx, object, options...)
}
