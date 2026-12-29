// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
			err := r.preflightFluxConfig(t.Context(), c3FluxRepository(), nil, "", "", []ConfigEntry{{Name: ".bicep", Namespace: "team-a"}})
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
			require.NoError(t, r.preflightFluxConfig(t.Context(), repo, nil, "", "", []ConfigEntry{{Name: "main.bicep", Namespace: "team-b", ResourceGroup: "rg-a"}}))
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

func TestC9FluxPreflightRequiresSourceGrant(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			// No Kubernetes client, Bicep or archive fetcher: preflight must not reach them
			// without a source grant.
			r := &FluxController{Authorization: c9Authorization(t, mode)}
			err := r.preflightFluxConfig(t.Context(), c9Repo(), nil, c9NamespaceUID, "", []ConfigEntry{{Name: "main.bicep", Namespace: "team-a", ResourceGroup: "rg-a"}})
			if mode == authz.ModeEnforce {
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
				require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestC9FluxPreflightReportsAdmissionRule(t *testing.T) {
	tests := []struct {
		namespace string
		rule      string
	}{
		{namespace: "radius-system", rule: authz.RuleControlPlaneNamespace},
		{namespace: "kube-system", rule: authz.RuleSystemNamespace},
	}
	for _, tt := range tests {
		t.Run(tt.namespace, func(t *testing.T) {
			authorization := c9Authorization(t, authz.ModeEnforce)
			grant, decision := authorization.GitOpsSources.Source(fluxAction, c9SourceNamespace, "platform", c9SourceURL)
			require.True(t, decision.Allowed)
			recorder := record.NewFakeRecorder(10)
			r := &FluxController{Authorization: authorization, EventRecorder: recorder}

			err := r.preflightFluxConfig(t.Context(), c9Repo(), grant, c9NamespaceUID, "", []ConfigEntry{{Name: "main.bicep", Namespace: tt.namespace, ResourceGroup: "rg-a"}})
			denied, ok := errors.AsType[*authz.DeniedError](err)
			require.True(t, ok, "expected a denial, got %v", err)
			require.Equal(t, v1.CodeAdmissionPolicyDenied, denied.Code)
			require.Equal(t, tt.rule, denied.Rule)
			require.Contains(t, <-recorder.Events, tt.namespace)
		})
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
				} else if tc == "namespace missing" {
					require.ErrorIs(t, err, errFluxSourceGone)
					require.Empty(t, uid)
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

// A GitRepository deleted while the controller reconciles its cached copy must end the
// reconcile without a denial, Warning event, artifact fetch or requeue in every mode.
func TestFluxSourceDeletedDuringReconcile(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, gone := range []string{"repository", "namespace"} {
			t.Run(string(mode)+"/"+gone, func(t *testing.T) {
				repo := c9Repo()
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: repo.Namespace, UID: c9NamespaceUID}}
				recorder := record.NewFakeRecorder(10)
				r := &FluxController{
					Client: c3FluxClient(t, repo.DeepCopy(), ns.DeepCopy()), Authorization: c9Authorization(t, mode),
					EventRecorder: recorder, FileSystem: filesystem.NewOSFS(), ArchiveFetcher: c3FailFetch{t: t},
				}
				// The cache still holds the source; the uncached read sees the deletion.
				r.SourceReader = c3Client(t, ns)
				if gone == "namespace" {
					r.SourceReader = c3Client(t, repo.DeepCopy())
				}
				result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
				require.NoError(t, err)
				require.Zero(t, result)
				require.Empty(t, drainC3Events(recorder))
			})
		}
	}
}

// A source deleted after the initial check stops the reconcile at the next continuity check:
// earlier template writes stay, and the guarded write does not run.
func TestFluxSourceDeletedBeforeTemplateWrite(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			config := "config:\n- name: a.bicep\n  namespace: team-a\n  resourceGroup: rg-a\n" +
				"- name: b.bicep\n  namespace: team-a\n  resourceGroup: rg-a\n"
			r, repo := c3FluxFixture(t, mode, config)
			r.ArchiveFetcher = c3FilesArchive{config: config, files: []string{"a.bicep", "b.bicep"}}
			recorder := record.NewFakeRecorder(10)
			reader := &c3FluxGoneReader{Reader: r.Client}
			builds := 0
			compiler := bicep.NewMockInterface(gomock.NewController(t))
			compiler.EXPECT().Call("build", gomock.Any(), "--outfile", gomock.Any()).Times(2).
				DoAndReturn(func(args ...string) ([]byte, error) {
					builds++
					reader.gone = builds == 2
					return nil, os.WriteFile(args[3], []byte(`{"resources":[]}`), 0600)
				})
			r.SourceReader, r.Bicep, r.EventRecorder = reader, compiler, recorder

			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
			require.NoError(t, err)
			require.Zero(t, result)
			requireNoLiveSourceEvent(t, recorder)
			dt := &radappiov1alpha3.DeploymentTemplate{}
			require.NoError(t, r.Client.Get(t.Context(), client.ObjectKey{Namespace: "team-a", Name: "a.bicep"}, dt), "earlier write stays")
			err = r.Client.Get(t.Context(), client.ObjectKey{Namespace: "team-a", Name: "b.bicep"}, dt)
			require.True(t, apierrors.IsNotFound(err), "guarded write must not run: %v", err)
		})
	}
}

// Enforce never prunes, so only the compatibility modes reach the prune continuity check.
func TestFluxSourceDeletedBeforePrune(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			var stale []client.Object
			for _, name := range []string{"old-a.bicep", "old-b.bicep"} {
				dt := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: name}, "{}", "{}", nil)
				dt.Spec.Repository = "repo"
				bindFluxSource(dt, c3FluxRepository(), "namespace-uid")
				stale = append(stale, dt)
			}
			r, repo := c3FluxFixture(t, mode, c3FluxConfig, stale...)
			recorder := record.NewFakeRecorder(10)
			reader := &c3FluxGoneReader{Reader: r.Client}
			deletes := 0
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.DeleteOption) error {
					deletes++
					reader.gone = true
					return c.Delete(ctx, object, options...)
				},
			})
			r.SourceReader, r.Bicep, r.EventRecorder = reader, c3BuildOK(t), recorder

			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
			require.NoError(t, err)
			require.Zero(t, result)
			requireNoLiveSourceEvent(t, recorder)
			require.Equal(t, 1, deletes, "the delete after the source disappears must not run")
			remaining := &radappiov1alpha3.DeploymentTemplateList{}
			require.NoError(t, r.Client.List(t.Context(), remaining, client.InNamespace("team-a")))
			names := []string{}
			for _, dt := range remaining.Items {
				names = append(names, dt.Name)
			}
			require.Len(t, names, 2, "main.bicep and one stale template remain: %v", names)
			require.Contains(t, names, "main.bicep")
		})
	}
}

// requireNoLiveSourceEvent ignores the c3 fixture's unrelated DryRun warnings (no source
// registry or reference checker) and checks that the deletion itself was not reported.
func requireNoLiveSourceEvent(t *testing.T, recorder *record.FakeRecorder) {
	t.Helper()
	for _, event := range drainC3Events(recorder) {
		require.NotContains(t, event, "Cannot verify live GitRepository")
	}
}

// c3FluxGoneReader reports the source as deleted once gone is set.
type c3FluxGoneReader struct {
	client.Reader
	gone bool
}

func (r *c3FluxGoneReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if r.gone {
		return apierrors.NewNotFound(sourcev1.GroupVersion.WithResource("gitrepositories").GroupResource(), key.Name)
	}
	return r.Reader.Get(ctx, key, object, options...)
}

type c3FilesArchive struct {
	config string
	files  []string
}

func (a c3FilesArchive) Fetch(_, _, dir string) error {
	if err := os.WriteFile(filepath.Join(dir, radiusConfigFileName), []byte(a.config), 0600); err != nil {
		return err
	}
	for _, name := range a.files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("// fixture"), 0600); err != nil {
			return err
		}
	}
	return nil
}

type c3FailFetch struct{ t *testing.T }

func (f c3FailFetch) Fetch(string, string, string) error {
	f.t.Error("a deleted source must not fetch its artifact")
	return errors.New("not fetched")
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
}

const (
	c9SourceNamespace = "flux-system"
	c9SourceURL       = "https://github.com/example/platform"
	c9NamespaceUID    = "22222222-2222-4222-8222-222222222222"
	c9OtherUID        = "33333333-3333-4333-8333-333333333333"
	c9Group           = "/planes/radius/local/resourceGroups/rg-c"
)

// c9Authorization maps team-a and team-c and registers flux-system/platform for team-a and
// team-b, so team-b is permitted for the source but unmapped and team-c is mapped but not
// permitted for the source.
func c9Authorization(t *testing.T, mode authz.Mode) ReconcileAuthorization {
	t.Helper()
	options := authz.Options{
		Mode: mode,
		NamespaceMappings: authz.NamespaceMappings{
			"team-a": {Revision: 1, ResourceGroups: []string{c3Group}},
			"team-c": {Revision: 1, ResourceGroups: []string{c9Group}},
		},
		GitOpsSources: authz.GitOpsSources{{
			Namespace: c9SourceNamespace, Name: "platform", URL: c9SourceURL,
			Revision: 7, Destinations: []string{"team-a", "team-b"},
		}},
	}
	policy, err := options.NewNamespacePolicy()
	require.NoError(t, err)
	sources, err := options.NewGitOpsSourcePolicy()
	require.NoError(t, err)
	return ReconcileAuthorization{Options: options, Policy: policy, GitOpsSources: sources}
}

func c9Repo() *sourcev1.GitRepository {
	return &sourcev1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: c9SourceNamespace, UID: c3UID, Generation: 1},
		Spec:       sourcev1.GitRepositorySpec{URL: c9SourceURL},
		Status: sourcev1.GitRepositoryStatus{
			Artifact:   &fluxmeta.Artifact{URL: "https://artifact.example", Revision: "revision"},
			Conditions: []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		},
	}
}

// c9References reports that a compile reads only file and the controller's ancestor bicepconfig.json.
func c9References(_ context.Context, file string) ([]string, error) {
	return []string{file, filepath.Join(filepath.Dir(filepath.Dir(file)), "bicepconfig.json")}, nil
}

// c9Template returns a template created from owner. An owner without a UID leaves it unbound.
func c9Template(namespace, name string, owner *sourcev1.GitRepository) *radappiov1alpha3.DeploymentTemplate {
	template := makeDeploymentTemplate(client.ObjectKey{Namespace: namespace, Name: name}, "old", "{}", nil)
	template.Spec.Repository = owner.Name
	bindFluxSource(template, owner, c9NamespaceUID)
	return template
}

func c9Config(entries ...[3]string) string {
	config := "config:\n"
	for _, entry := range entries {
		config += fmt.Sprintf("- name: %s\n  namespace: %s\n  resourceGroup: %s\n", entry[0], entry[1], entry[2])
	}
	return config
}

func TestC9FluxTrustedSources(t *testing.T) {
	teamA := [3]string{"main.bicep", "team-a", "rg-a"}
	stale := client.ObjectKey{Namespace: "team-a", Name: "stale.bicep"}
	mainKey := client.ObjectKey{Namespace: "team-a", Name: "main.bicep"}
	staleTemplate := func(repo *sourcev1.GitRepository) []client.Object {
		return []client.Object{c9Template(stale.Namespace, stale.Name, repo)}
	}
	recreated := func(repo *sourcev1.GitRepository) {
		repo.UID = c9OtherUID
	}
	revoked := func(t *testing.T, a *ReconcileAuthorization) {
		options := a.Options
		options.GitOpsSources = authz.GitOpsSources{{
			Namespace: c9SourceNamespace, Name: "other", URL: c9SourceURL, Revision: 8, Destinations: []string{"team-a"},
		}}
		sources, err := options.NewGitOpsSourcePolicy()
		require.NoError(t, err)
		a.Options, a.GitOpsSources = options, sources
	}
	notTrusted, notReady := "not an administrator-trusted GitOps source", "not Ready for the current generation"
	tests := []struct {
		name    string
		repo    func(*sourcev1.GitRepository)
		auth    func(*testing.T, *ReconcileAuthorization)
		reader  func(*testing.T, client.Client, *sourcev1.GitRepository) client.Reader
		refs    func(context.Context, string) ([]string, error)
		noRefs  bool
		entries [][3]string // default: teamA; the first entry's template is checked
		objects func(*sourcev1.GitRepository) []client.Object
		// builds (default 1) and legacyWrites (default 2) apply to Off, DryRun and an allowed Enforce reconcile.
		builds, legacyWrites int
		// dryRunEvent (default enforceEvent) is a warning DryRun reports and continues past;
		// dryRunEvents, when set, are all DryRun events.
		dryRunEvent  string
		dryRunEvents []string
		// A non-empty enforceCode rejects the whole revision: no builds and enforceWrites writes.
		enforceCode   string
		enforceErr    bool
		enforceEvent  string
		enforceFetch  int
		enforceWrites int
		enforceKept   []client.ObjectKey
		// enforceRetained expects an allowed Enforce reconcile to report its kept stale template with one TemplateRetained event.
		enforceRetained bool
	}{
		{
			name: "registered source never prunes in Enforce", objects: staleTemplate, legacyWrites: 3,
			enforceFetch: 1, enforceWrites: 2, enforceKept: []client.ObjectKey{mainKey, stale}, enforceRetained: true,
		},
		{
			name:         "normalized URL equivalent",
			repo:         func(r *sourcev1.GitRepository) { r.Spec.URL = "HTTPS://GitHub.com:443/example/platform" },
			enforceFetch: 1, enforceWrites: 2, enforceKept: []client.ObjectKey{mainKey},
		},
		{
			name: "unregistered source", repo: func(r *sourcev1.GitRepository) { r.Name = "unregistered" },
			objects: staleTemplate, legacyWrites: 3,
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: notTrusted, enforceKept: []client.ObjectKey{stale},
		},
		{
			name:        "URL mismatch",
			repo:        func(r *sourcev1.GitRepository) { r.Spec.URL = "https://user:sentinel@github.com/example/platform" },
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: "its URL differs from the registration",
		},
		{
			name:        "artifact from an earlier generation",
			repo:        func(r *sourcev1.GitRepository) { r.Generation = 2 },
			enforceCode: v1.CodeAuthorizationUnavailable, enforceEvent: notReady,
		},
		{
			name:        "artifact not Ready",
			repo:        func(r *sourcev1.GitRepository) { r.Status.Conditions[0].Status = metav1.ConditionFalse },
			enforceCode: v1.CodeAuthorizationUnavailable, enforceEvent: notReady,
		},
		{
			name: "Bicep file reads outside the artifact",
			refs: func(_ context.Context, file string) ([]string, error) {
				return []string{filepath.Join(filepath.Dir(file), "..", "controller-secret")}, nil
			},
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: "main.bicep reads a file outside the GitOps artifact", enforceFetch: 1,
		},
		{
			name: "Bicep file references unavailable", noRefs: true,
			enforceCode: v1.CodeAuthorizationUnavailable, enforceEvent: "No Bicep file reference checker is configured", enforceFetch: 1,
		},
		{
			name:       "Bicep file reference checker fails",
			refs:       func(context.Context, string) ([]string, error) { return nil, errors.New("bicep exited") },
			enforceErr: true, enforceCode: v1.CodeAuthorizationUnavailable, enforceEvent: "Cannot list the files main.bicep reads: bicep exited", enforceFetch: 1,
		},
		{
			name: "unregistered source writing an unmapped group", repo: func(r *sourcev1.GitRepository) { r.Name = "unregistered" },
			entries: [][3]string{{"main.bicep", c9SourceNamespace, "rg-b"}},
			dryRunEvents: []string{
				"Warning AuthorizationFailed GitRepository flux-system/unregistered is not an administrator-trusted GitOps source: it is not in global.rbac.gitopsSources or its URL differs from the registration. Enforce would reject this revision; DryRun still builds and applies it.",
				`Warning AuthorizationFailed Namespace "flux-system" is not mapped to resource group "rg-b".`,
			},
			enforceCode:  v1.CodeAuthorizationFailed,
			enforceEvent: "Radius did not build this revision or create, update or delete any namespace or DeploymentTemplate.",
		},
		{
			name: "revoked source keeps templates", auth: revoked, objects: staleTemplate, legacyWrites: 3,
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: notTrusted, enforceKept: []client.ObjectKey{stale},
		},
		{
			name:        "registry unavailable",
			auth:        func(_ *testing.T, a *ReconcileAuthorization) { a.GitOpsSources = nil },
			enforceCode: v1.CodeAuthorizationUnavailable, enforceEvent: "registry is unavailable",
		},
		{
			name: "included repositories",
			repo: func(r *sourcev1.GitRepository) {
				r.Spec.Include = []sourcev1.GitRepositoryInclude{{GitRepositoryRef: fluxmeta.LocalObjectReference{Name: "other"}}}
			},
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: "includes other GitRepositories",
		},
		{
			name: "live GitRepository replaced",
			reader: func(t *testing.T, c client.Client, repo *sourcev1.GitRepository) client.Reader {
				live := repo.DeepCopy()
				live.UID = c9OtherUID
				return c3Client(t, live, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: repo.Namespace, UID: c9NamespaceUID}})
			},
			objects: staleTemplate, legacyWrites: 3,
			enforceErr: true, enforceCode: v1.CodeExecutionRecordNotActive, enforceEvent: "must not be rebound",
			enforceKept: []client.ObjectKey{stale},
		},
		{
			name: "recreated GitRepository does not adopt templates", repo: recreated,
			objects: func(*sourcev1.GitRepository) []client.Object {
				return []client.Object{c9Template(mainKey.Namespace, mainKey.Name, c9Repo())}
			},
			dryRunEvents: []string{}, // C3: DryRun must not disclose a foreign-namespace collision.
			enforceCode:  v1.CodeAuthorizationFailed, enforceEvent: "team-a/main.bicep exists and is not bound to this GitOps source",
			enforceFetch: 1, enforceKept: []client.ObjectKey{mainKey},
		},
		{
			name: "forbidden destination", entries: [][3]string{{"main.bicep", "team-c", "rg-c"}},
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: `(registry revision 7) is not permitted to write namespace "team-c"`, enforceFetch: 1,
		},
		{
			name: "control-plane destination", entries: [][3]string{{"main.bicep", "radius-system", "rg-a"}},
			dryRunEvent: `not permitted to write namespace "radius-system"`,
			enforceCode: v1.CodeAdmissionPolicyDenied, enforceEvent: "radius-system", enforceFetch: 1,
		},
		{
			name: "unmapped destination", entries: [][3]string{{"main.bicep", "team-b", "rg-b"}},
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: `Namespace "team-b" is not mapped`, enforceFetch: 1,
		},
		{
			name:    "mixed valid and invalid destinations reject the whole revision",
			entries: [][3]string{teamA, {"second.bicep", "team-c", "rg-c"}}, objects: staleTemplate, builds: 2, legacyWrites: 5,
			enforceCode: v1.CodeAuthorizationFailed, enforceEvent: `not permitted to write namespace "team-c"`,
			enforceFetch: 1, enforceKept: []client.ObjectKey{stale},
		},
	}
	for i := range tests {
		tc := &tests[i]
		if tc.entries == nil {
			tc.entries = [][3]string{teamA}
		}
		tc.builds, tc.legacyWrites = cmp.Or(tc.builds, 1), cmp.Or(tc.legacyWrites, 2)
		tc.dryRunEvent = cmp.Or(tc.dryRunEvent, tc.enforceEvent)
	}
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, tc := range tests {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				repo := c9Repo()
				if tc.repo != nil {
					tc.repo(repo)
				}
				authorization := c9Authorization(t, mode)
				if tc.auth != nil {
					tc.auth(t, &authorization)
				}
				objects := []client.Object{repo, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: repo.Namespace, UID: c9NamespaceUID}}}
				if tc.objects != nil {
					objects = append(objects, tc.objects(repo)...)
				}
				c := c3FluxClient(t, objects...)
				var reader client.Reader = c
				if tc.reader != nil {
					reader = tc.reader(t, c, repo)
				}
				enforce := mode == authz.ModeEnforce
				denied := tc.enforceCode != ""
				builds := tc.builds
				if enforce && denied {
					builds = 0
				}
				// The mock fails the test on any unexpected Bicep call.
				compiler := bicep.NewMockInterface(gomock.NewController(t))
				compiler.EXPECT().Call("build", gomock.Any(), "--outfile", gomock.Any()).Times(builds).
					DoAndReturn(func(args ...string) ([]byte, error) {
						return nil, os.WriteFile(args[3], []byte(`{"resources":[]}`), 0600)
					})
				writer := &c3WriteCounter{Client: c}
				fetcher := &c7CountingArchive{c3Archive: c3Archive{config: c9Config(tc.entries...)}}
				key := client.ObjectKey{Namespace: tc.entries[0][1], Name: tc.entries[0][0]}
				recorder := record.NewFakeRecorder(50)
				r := &FluxController{
					Client: writer, SourceReader: reader, Authorization: authorization, EventRecorder: recorder,
					FileSystem: filesystem.NewOSFS(), ArchiveFetcher: fetcher, Bicep: compiler, FileReferences: c9References,
				}
				if tc.refs != nil || tc.noRefs {
					r.FileReferences = tc.refs
				}

				result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)})
				require.Equal(t, ctrl.Result{}, result)
				close(recorder.Events)
				events := []string{}
				for event := range recorder.Events {
					require.NotContains(t, event, "sentinel", "events must not disclose source URLs")
					events = append(events, event)
				}

				if !enforce {
					require.NoError(t, err, "Off and DryRun warn and continue")
					require.Equal(t, 1, fetcher.fetches)
					require.Equal(t, tc.legacyWrites, writer.writes)
					if mode == authz.ModeDryRun && tc.dryRunEvents != nil {
						require.Equal(t, tc.dryRunEvents, events)
					} else if mode == authz.ModeDryRun && tc.dryRunEvent != "" {
						require.True(t, slices.ContainsFunc(events, func(e string) bool { return strings.Contains(e, tc.dryRunEvent) }), "events: %v", events)
					}
					for _, event := range events {
						require.NotContains(t, event, "did not build", "only Enforce reports that nothing was written")
					}
					require.NoError(t, c.Get(t.Context(), key, &radappiov1alpha3.DeploymentTemplate{}), "%s applies the revision", mode)
					if mode == authz.ModeOff {
						for _, event := range events {
							require.True(t, strings.Contains(event, "legacy compatibility") || strings.Contains(event, "must not be rebound"),
								"Off reports only C3 continuity warnings, not source or mapping decisions: %s", event)
						}
					}
					return
				}
				if tc.enforceErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err, "enforced denials do not requeue")
				}
				if !denied && tc.enforceFetch == 0 {
					tc.enforceFetch = 1
				}
				require.Equal(t, tc.enforceFetch, fetcher.fetches)
				require.Equal(t, tc.enforceWrites, writer.writes)
				switch {
				case tc.enforceRetained:
					require.Len(t, events, 1)
					require.Equal(t, corev1.EventTypeWarning+" "+EventTemplateRetained+" GitRepository "+client.ObjectKeyFromObject(repo).String()+
						" no longer declares this template. Enforce does not prune DeploymentTemplates; delete this one explicitly if it is no longer needed.", events[0])
				case tc.enforceEvent == "":
					require.Empty(t, events)
				default:
					require.Len(t, events, 1)
					require.True(t, strings.HasPrefix(events[0], corev1.EventTypeWarning+" "+tc.enforceCode+" "), events[0])
					require.Contains(t, events[0], tc.enforceEvent)
				}
				for _, key := range tc.enforceKept {
					require.NoError(t, c.Get(t.Context(), key, &radappiov1alpha3.DeploymentTemplate{}), key.String())
				}
				if !denied {
					created := &radappiov1alpha3.DeploymentTemplate{}
					require.NoError(t, c.Get(t.Context(), key, created))
					require.Equal(t, `{"resources":[]}`, created.Spec.Template)
					require.True(t, fluxSourceMatches(created, repo, c9NamespaceUID), "created templates are bound to the source")
				} else if !slices.Contains(tc.enforceKept, key) {
					require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, &radappiov1alpha3.DeploymentTemplate{})), "Enforce writes nothing")
				}
			})
		}
	}
}

type c7CountingArchive struct {
	c3Archive
	fetches int
}

func (a *c7CountingArchive) Fetch(url, digest, dir string) error {
	a.fetches++
	if err := a.c3Archive.Fetch(url, digest, dir); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "second.bicep"), []byte("// fixture"), 0600)
}

func TestC9FluxUpdateRequiresSourceBinding(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, bound := range []bool{true, false} {
			t.Run(string(mode)+"/bound="+boolName(bound), func(t *testing.T) {
				repo := c9Repo()
				owner := repo.DeepCopy()
				if !bound {
					owner.UID = c9OtherUID
				}
				template := c9Template("team-a", "main.bicep", owner)
				c := c3Client(t, template)
				writer := &c3WriteCounter{Client: c}
				r := &FluxController{Client: writer, Authorization: c9Authorization(t, mode)}
				err := r.createOrUpdateDeploymentTemplate(t.Context(), template.Name, template.Namespace, "new", "{}", nil, nil, repo, c9NamespaceUID)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
				if mode == authz.ModeEnforce && !bound {
					require.Error(t, err)
					require.Zero(t, writer.writes)
					require.Equal(t, "old", template.Spec.Template)
					return
				}
				require.NoError(t, err)
				require.Equal(t, 1, writer.writes)
				require.Equal(t, "new", template.Spec.Template)
				require.True(t, fluxSourceMatches(template, repo, c9NamespaceUID))
			})
		}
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

func (c *c3WriteCounter) Patch(ctx context.Context, object client.Object, patch client.Patch, options ...client.PatchOption) error {
	c.writes++
	return c.Client.Patch(ctx, object, patch, options...)
}

func (c *c3WriteCounter) DeleteAllOf(ctx context.Context, object client.Object, options ...client.DeleteAllOfOption) error {
	c.writes++
	return c.Client.DeleteAllOf(ctx, object, options...)
}

// TestC9FluxPreflightFailuresRequeue checks that a transient read or Bicep reference checker
// failure is retried, not treated as a denial: once the failure clears, the same revision
// applies without a source change or restart.
func TestC9FluxPreflightFailuresRequeue(t *testing.T) {
	for _, templateRead := range []bool{true, false} {
		t.Run(fmt.Sprintf("templateRead=%t", templateRead), func(t *testing.T) {
			repo := c9Repo()
			c := c3FluxClient(t, repo, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: repo.Namespace, UID: c9NamespaceUID}})
			failing := true
			writer := &c3WriteCounter{Client: c9TemplateReadFailure{Client: c, failing: &failing, templates: templateRead}}
			r := &FluxController{
				Client: writer, SourceReader: c, Authorization: c9Authorization(t, authz.ModeEnforce),
				FileSystem: filesystem.NewOSFS(), Bicep: c3BuildOK(t),
				ArchiveFetcher: c3Archive{config: c9Config([3]string{"main.bicep", "team-a", "rg-a"})},
				FileReferences: func(ctx context.Context, file string) ([]string, error) {
					if failing && !templateRead {
						return nil, errors.New("bicep jsonrpc timed out")
					}
					return c9References(ctx, file)
				},
			}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(repo)}
			_, err := r.Reconcile(t.Context(), request)
			require.ErrorContains(t, err, map[bool]string{true: "template read failed", false: "bicep jsonrpc timed out"}[templateRead])
			require.Zero(t, writer.writes)

			failing = false
			_, err = r.Reconcile(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "team-a", Name: "main.bicep"}, &radappiov1alpha3.DeploymentTemplate{}))
		})
	}
}

type c9TemplateReadFailure struct {
	client.Client
	failing   *bool
	templates bool
}

func (c c9TemplateReadFailure) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, ok := object.(*radappiov1alpha3.DeploymentTemplate); ok && *c.failing && c.templates {
		return errors.New("template read failed")
	}
	return c.Client.Get(ctx, key, object, options...)
}
