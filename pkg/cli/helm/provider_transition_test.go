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
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// This is serialized saved-state input, not simulated execution or observation.
func providerJournalFixture(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	state := providerTransitionState{Version: 2, Phase: providerComplete,
		Plan: providerTransitionPlan{
			ID: uuid.NewString(), Namespace: RadiusSystemNamespace, Release: radiusReleaseName,
			Source: "radius", Target: "external", Mode: "enforce",
			Aggregation: providerAggregationSnapshot{
				Complete: true, APIServiceUID: "api", JournalUID: "aggregation",
				Revision: uuid.NewString() + "/complete", Scope: rotationAggregationOnly,
				TrustSHA256: strings.Repeat("a", 64), SignerSHA256: strings.Repeat("b", 64),
			},
		}}
	for _, name := range []string{"ucp", "applications-rp", "dynamic-rp", "controller", "bicep-de"} {
		state.Plan.Workloads = append(state.Plan.Workloads, providerTransitionWorkload{
			Name: name, UID: "workload", ResourceVersion: "1", Replicas: 1,
			SourceSHA256: strings.Repeat("a", 64), TargetSHA256: strings.Repeat("b", 64),
			MetadataSHA256: strings.Repeat("c", 64),
		})
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: identityProviderJournal, Namespace: RadiusSystemNamespace,
			UID: "journal", ResourceVersion: "1", Labels: map[string]string{identityProviderMarker: radiusReleaseName}},
		Data: map[string]string{identityProviderStateKey: string(data)},
	}
}

func TestProviderJournalReadOnlyCompatibility(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*corev1.ConfigMap)
		want string
	}{
		{"complete", func(*corev1.ConfigMap) {}, ""},
		{"legacy complete", func(cm *corev1.ConfigMap) { cm.Data[identityProviderStateKey] = `{"version":1,"phase":"complete"}` }, "legacy or unsupported"},
		{"legacy unfinished", func(cm *corev1.ConfigMap) { cm.Data[identityProviderStateKey] = `{"version":1,"phase":"stopping"}` }, "legacy or unsupported"},
		{"malformed", func(cm *corev1.ConfigMap) { cm.Data[identityProviderStateKey] = "{" }, "invalid"},
		{"duplicate escaped phase", func(cm *corev1.ConfigMap) {
			cm.Data[identityProviderStateKey] = strings.Replace(cm.Data[identityProviderStateKey], `"phase":`, `"\u0070hase":"stopping","phase":`, 1)
		}, "invalid"},
		{"case-folded phase", func(cm *corev1.ConfigMap) {
			cm.Data[identityProviderStateKey] = strings.Replace(cm.Data[identityProviderStateKey], `"phase":`, `"phase":"stopping","Phase":`, 1)
		}, "duplicate"},
		{"case-folded version", func(cm *corev1.ConfigMap) {
			cm.Data[identityProviderStateKey] = strings.Replace(cm.Data[identityProviderStateKey], `"version":`, `"version":1,"Version":`, 1)
		}, "duplicate"},
		{"folded workload digest inside array", func(cm *corev1.ConfigMap) {
			cm.Data[identityProviderStateKey] = strings.Replace(cm.Data[identityProviderStateKey], `"sourceSHA256":`, `"sourceSHA256":"","\u017fourceSHA256":`, 1)
		}, "duplicate"},
		{"trailing JSON", func(cm *corev1.ConfigMap) { cm.Data[identityProviderStateKey] += "{}" }, "trailing"},
		{"unknown fields", func(cm *corev1.ConfigMap) {
			cm.Data[identityProviderStateKey] = strings.Replace(cm.Data[identityProviderStateKey], `"version":`, `"unknown":true,"version":`, 1)
		}, "invalid"},
		{"oversized", func(cm *corev1.ConfigMap) { cm.Data[identityProviderStateKey] = strings.Repeat("x", 65537) }, "invalid"},
		{"wrong owner", func(cm *corev1.ConfigMap) { cm.Labels[identityProviderMarker] = "other" }, "ownership"},
		{"wrong namespace", func(cm *corev1.ConfigMap) {
			cm.Data[identityProviderStateKey] = strings.ReplaceAll(cm.Data[identityProviderStateKey], RadiusSystemNamespace, "other")
		}, "namespace"},
		{"controller substituted", func(cm *corev1.ConfigMap) {
			cm.Data[identityProviderStateKey] = strings.ReplaceAll(cm.Data[identityProviderStateKey], `"controller"`, `"ucp"`)
		}, "workload"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cm := providerJournalFixture(t)
			tt.edit(cm)
			kube := fake.NewClientset(cm)
			store := &rotationStore{kube: kube, namespace: cm.Namespace, release: radiusReleaseName}
			err := (&Impl{}).checkCompletedProviderJournal(t.Context(), store)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
			for _, action := range kube.Actions() {
				require.Equal(t, "get", action.GetVerb())
			}
			retained, err := kube.CoreV1().ConfigMaps(cm.Namespace).Get(t.Context(), cm.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, cm, retained)
		})
	}
	for _, phase := range []string{"stopping", "staging", "starting", "verifying", "recording"} {
		cm := providerJournalFixture(t)
		cm.Data[identityProviderStateKey] = strings.Replace(cm.Data[identityProviderStateKey], `"phase":"complete"`, `"phase":"`+phase+`"`, 1)
		require.Error(t, validateCompletedProviderTransitionJournal(cm, cm.Namespace, radiusReleaseName))
	}
	cm := providerJournalFixture(t)
	var state providerTransitionState
	require.NoError(t, json.Unmarshal([]byte(cm.Data[identityProviderStateKey]), &state))
	state.Plan.Workloads = state.Plan.Workloads[:4]
	require.ErrorContains(t, state.validate(), "all five")
	sentinel := errors.New("additional policy rejected")
	impl := &Impl{validateCompletedProviderJournal: func(*corev1.ConfigMap) error { return sentinel }}
	require.ErrorIs(t, impl.completedProviderJournalValidator(cm.Namespace, radiusReleaseName)(cm), sentinel)
	kube := fake.NewClientset()
	store := &rotationStore{kube: kube, namespace: cm.Namespace}
	require.NoError(t, (&Impl{}).checkCompletedProviderJournal(t.Context(), store))
	kube.PrependReactor("get", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, sentinel
	})
	require.ErrorIs(t, (&Impl{}).checkCompletedProviderJournal(t.Context(), store), sentinel)
}

// certManagerLookupOnly returns a Helm client that permits only uninstall's
// up-front cert-manager ownership lookup and fails on any other Helm call.
func certManagerLookupOnly(t *testing.T) HelmClient {
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
	return client
}

func providerEntryCalls(i *Impl) map[string]func(context.Context) error {
	options := NewDefaultClusterOptions()
	return map[string]func(context.Context) error{
		"install":             func(ctx context.Context) error { return i.InstallRadius(ctx, options, "") },
		"upgrade":             func(ctx context.Context) error { return i.UpgradeRadius(ctx, options, "") },
		"uninstall":           func(ctx context.Context) error { return i.UninstallRadius(ctx, options, "", CertManagerRelease{}) },
		"uninstall preflight": func(ctx context.Context) error { return i.CheckRadiusUninstall(ctx, options, "", CertManagerRelease{}) },
		"rollback":            func(ctx context.Context) error { return i.RollbackRadius(ctx, "") },
		"rollback revision":   func(ctx context.Context) error { return i.RollbackRadiusToRevision(ctx, "", 1) },
	}
}

func TestProviderJournalPinnedSchema(t *testing.T) {
	for _, edit := range []func(*providerTransitionState){
		func(s *providerTransitionState) { s.Plan.Source = "mesh" },
		func(s *providerTransitionState) { s.Plan.Target = s.Plan.Source },
		func(s *providerTransitionState) { s.Plan.Mode = "off" },
		func(s *providerTransitionState) { s.Plan.PreviousJournalUID = "unpaired" },
		func(s *providerTransitionState) { s.Plan.Workloads[0].PreviousMarker = uuid.NewString() + "/starting" },
		func(s *providerTransitionState) { s.Plan.Aggregation.Complete = false },
		func(s *providerTransitionState) { s.Plan.Aggregation.JournalUID = "" },
		func(s *providerTransitionState) { s.Plan.Aggregation.Scope = "" },
		func(s *providerTransitionState) { s.Plan.Aggregation.Revision = uuid.NewString() + "/issue" },
		func(s *providerTransitionState) { s.Plan.Aggregation.SignerSHA256 = strings.Repeat("A", 64) },
		func(s *providerTransitionState) { s.Plan.Workloads[0].ResourceVersion = "" },
		func(s *providerTransitionState) { s.Plan.Workloads[0].UID = "" },
		func(s *providerTransitionState) { s.Plan.Workloads[0].Replicas = -1 },
		func(s *providerTransitionState) { s.Plan.Workloads[0].TargetSHA256 = s.Plan.Workloads[0].SourceSHA256 },
		func(s *providerTransitionState) { s.Plan.Helm.SourceRevision = 0 },
		func(s *providerTransitionState) { s.Plan.Helm.TargetValuesSHA256 = "" },
		func(s *providerTransitionState) { s.Plan.Workloads[0].HelmMetadataSHA256 = "" },
		func(s *providerTransitionState) {
			s.Plan.Helm.TargetConfigurations = s.Plan.Helm.TargetConfigurations[:4]
		},
		func(s *providerTransitionState) { s.Plan.Configurations[0].UID = "" },
		func(s *providerTransitionState) {
			s.Plan.Configurations = append(s.Plan.Configurations, s.Plan.Configurations[0])
		},
	} {
		var state providerTransitionState
		cm := providerJournalFixture(t)
		require.NoError(t, json.Unmarshal([]byte(cm.Data[identityProviderStateKey]), &state))
		hash := strings.Repeat("a", 64)
		state.Plan.Helm = &providerHelmIntent{SourceRevision: 1, ChartSHA256: hash,
			SourceValuesSHA256: hash, SourceManifestSHA256: hash, TargetValuesSHA256: hash}
		for index := range state.Plan.Workloads {
			state.Plan.Workloads[index].HelmMetadataSHA256 = hash
		}
		for _, base := range []string{"ucp-config", "applications-rp-config", "dynamic-rp-config", "controller-config", "bicep-de-config"} {
			name := base + "-" + strings.ReplaceAll(state.Plan.ID, "-", "")
			state.Plan.Helm.TargetConfigurations = append(state.Plan.Helm.TargetConfigurations, name)
			state.Plan.Configurations = append(state.Plan.Configurations, providerTransitionConfig{
				Name: name, UID: "configuration", ResourceVersion: "1", SHA256: hash,
			})
		}
		require.NoError(t, state.validate(), "completed saved Helm intent remains readable")
		edit(&state)
		require.Error(t, state.validate())
	}
}

// providerJournalGuardErrors maps rejected journal states to the guard's own
// error so an unrelated lease or initialization failure cannot satisfy a test.
var providerJournalGuardErrors = map[string]string{
	`{"version":1,"phase":"stopping"}`: "legacy or unsupported provider journal",
	`{"version":1,"phase":"complete"}`: "legacy or unsupported provider journal",
	`{"version":2,"phase":"complete"}`: "invalid provider transition identity",
	"{":                                "invalid provider transition journal JSON",
}

func TestProviderJournalPublicEntriesBeforeWrites(t *testing.T) {
	for _, raw := range []string{`{"version":1,"phase":"complete"}`, `{"version":2,"phase":"complete"}`, "{"} {
		cm := providerJournalFixture(t)
		cm.Data[identityProviderStateKey] = raw
		for name := range providerEntryCalls(&Impl{}) {
			t.Run(name+"/"+raw, func(t *testing.T) {
				kube := fake.NewClientset(cm)
				store := &rotationStore{kube: kube, namespace: cm.Namespace, release: radiusReleaseName}
				impl := &Impl{Helm: certManagerLookupOnly(t), newRotationStore: func(string, string) (*rotationStore, error) { return store, nil }}
				require.ErrorContains(t, providerEntryCalls(impl)[name](t.Context()), providerJournalGuardErrors[raw])
				read := false
				for _, action := range kube.Actions() {
					require.Equal(t, "get", action.GetVerb())
					if get, ok := action.(ktesting.GetAction); ok && get.GetResource().Resource == "configmaps" && get.GetName() == identityProviderJournal {
						read = true
					}
				}
				require.True(t, read, "entry point did not read the provider journal")
			})
		}
	}
	// Ordinary operation guards accepted full completed-v2 input before this
	// reduction. Keep that read-only behavior rather than rejecting every journal.
	cm := providerJournalFixture(t)
	kube := fake.NewClientset(cm)
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	store := &rotationStore{kube: kube, dynamic: dynamic, namespace: cm.Namespace, release: radiusReleaseName}
	impl := &Impl{newRotationStore: func(string, string) (*rotationStore, error) { return store, nil }}
	for _, operation := range []string{"install", "upgrade", "uninstall", "rollback"} {
		require.NoError(t, impl.guardCertificateRotation(t.Context(), "", cm.Namespace, operation, nil))
	}
	for _, actions := range [][]ktesting.Action{kube.Actions(), dynamic.Actions()} {
		for _, action := range actions {
			require.Contains(t, []string{"get", "list"}, action.GetVerb())
		}
	}
}

// Retries the chart admits without ucp-config must still reach it.
func TestProviderRecordBeforeRenderKeepsChartRetries(t *testing.T) {
	deployed := []*releasev1.Release{{Version: 1, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}}
	failed := []*releasev1.Release{{Version: 1, Info: &releasev1.Info{Status: releasecommon.StatusFailed}}}
	legacyOff := stageProviderRecord("radius")
	delete(legacyOff.Annotations, "radius.io/tls-provider")
	legacyOff.Data = map[string]string{"ucp-config.yaml": "server:\n  port: 9443\n"}
	published := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: initialCertificateJournal, Namespace: RadiusSystemNamespace},
		Data: map[string]string{rotationJournalKey: `{"phase":"published"}`}}
	for _, tc := range []struct {
		name    string
		history []*releasev1.Release
		objects []runtime.Object
		want    string
	}{
		{name: "failed-only retry", history: failed},
		{name: "published bootstrap", history: deployed, objects: []runtime.Object{published}},
		{name: "legacy Off record", history: deployed, objects: []runtime.Object{legacyOff}},
		{name: "deployed without record", history: deployed, want: "ucp-config, which records the installed TLS provider, is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			impl := &Impl{newRotationStore: func(string, string) (*rotationStore, error) {
				return &rotationStore{kube: fake.NewClientset(tc.objects...), namespace: RadiusSystemNamespace, release: radiusReleaseName}, nil
			}}
			err := impl.checkProviderBeforeChange(t.Context(), "", NewDefaultClusterOptions(), "upgrade",
				loadStageTestChart(t), tc.history, map[string]any{}, nil)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

// Install, upgrade, reinstall and bootstrap retries refuse what the chart's
// provider guard rejects before they change cert-manager, Secrets or the release.
func TestProviderCheckedBeforeAnyChange(t *testing.T) {
	configMaps := corev1.SchemeGroupVersion.WithResource("configmaps")
	put := func(t *testing.T, tracker ktesting.ObjectTracker, object *corev1.ConfigMap) {
		if _, err := tracker.Get(configMaps, object.Namespace, object.Name); err == nil {
			require.NoError(t, tracker.Update(configMaps, object, object.Namespace))
		} else {
			require.NoError(t, tracker.Add(object))
		}
	}
	dependencyWrite := errors.New("observed cert-manager dependency change")
	certManagerHelm := func(t *testing.T) *MockHelmClient {
		client := NewMockHelmClient(gomock.NewController(t))
		client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{
			Name: certManagerReleaseName, Labels: radManagedByLabels(),
			Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
			Chart: &chart.Chart{Metadata: &chart.Metadata{Version: CertManagerChartDefaultVersion}},
		}, nil).AnyTimes()
		client.EXPECT().RunHelmPull(gomock.Any(), certManagerReleaseName).Return("", dependencyWrite).AnyTimes()
		client.EXPECT().MigrateControllerStrategy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(dependencyWrite).AnyTimes()
		return client
	}
	// Each entry prepares its cluster, applies edit to it with the provider that
	// the entry records, and returns the call and the clients it may change.
	type edit func(t *testing.T, tracker ktesting.ObjectTracker, recorded string)
	deployed := func(reinstall bool) func(*testing.T, edit) (func() error, []*ktesting.Fake) {
		return func(t *testing.T, change edit) (func() error, []*ktesting.Fake) {
			client := certManagerHelm(t)
			client.EXPECT().LoadChart("chart").Return(loadStageTestChart(t), nil)
			c := newStageCluster(t, nil, true)
			change(t, c.kube.Tracker(), "radius")
			options := NewDefaultClusterOptions()
			options.Contour.Disabled = true
			options.Radius.ChartPath = "chart"
			options.Radius.SetArgs = []string{"global.rbac.enabled=true"}
			options.RadiusInstalled, options.RadiusReleaseValues = true, authzOnValues
			expectRadiusBaseline(t, client, options)
			impl := c.impl(client)
			run := func() error { return impl.UpgradeRadius(t.Context(), options, "test-context") }
			if reinstall {
				options.Radius.Reinstall = true
				run = func() error { return impl.InstallRadius(t.Context(), options, "test-context") }
			}
			return run, []*ktesting.Fake{&c.kube.Fake, &c.dynamic.Fake}
		}
	}
	bootstrapRetry := func(published bool) func(*testing.T, edit) (func() error, []*ktesting.Fake) {
		return func(t *testing.T, change edit) (func() error, []*ktesting.Fake) {
			b, _ := initialControllerFixture(t, "selfSigned", "external")
			kube, dynamic := b.store.kube.(*fake.Clientset), b.store.dynamic.(*dynamicfake.FakeDynamicClient)
			interrupted := errors.New("interrupted bootstrap")
			if published {
				b.applyFixture = func(context.Context) error { return interrupted }
			} else {
				dynamic.PrependReactor("create", "certificates", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, interrupted
				})
			}
			require.ErrorIs(t, b.run(t.Context()), interrupted)
			dynamic.ReactionChain = dynamic.ReactionChain[1:]
			change(t, kube.Tracker(), "external")
			options := b.options
			options.Radius.ChartPath = "chart"
			options.Contour.Disabled = true
			client := certManagerHelm(t)
			client.EXPECT().LoadChart("chart").Return(cloneChart(b.selected), nil)
			if published {
				previous := &releasev1.Release{Name: b.store.release, Namespace: b.store.namespace, Version: 1,
					Chart: cloneChart(b.selected), Config: copyValues(b.values),
					Labels: map[string]string{initialCertificateIntent: b.state.ID},
					Info:   &releasev1.Info{Status: releasecommon.StatusFailed}}
				options.Radius.Reinstall, options.RadiusInstalled = true, true
				options.RadiusReleaseValues, options.RadiusReleaseChart = previous.Config, previous.Chart
				client.EXPECT().RunHelmHistory(gomock.Any(), b.store.release).Return([]*releasev1.Release{previous}, nil)
			} else {
				options.Radius.SetArgs = []string{"global.rbac.enabled=true", "global.rbac.tls.provider=external"}
				client.EXPECT().RunHelmHistory(gomock.Any(), b.store.release).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
			}
			b.impl.Helm = client
			b.impl.newCertManagerClients = func(string) (kubernetes.Interface, apiextclient.Interface, error) {
				return nil, nil, dependencyWrite
			}
			return func() error { return b.impl.InstallRadius(t.Context(), options, "") }, []*ktesting.Fake{&kube.Fake, &dynamic.Fake}
		}
	}
	entries := map[string]struct {
		setup    func(*testing.T, edit) (func() error, []*ktesting.Fake)
		deployed bool
	}{
		"upgrade":                   {deployed(false), true},
		"install --reinstall":       {deployed(true), true},
		"preparing bootstrap retry": {setup: bootstrapRetry(false)},
		"published bootstrap retry": {setup: bootstrapRetry(true)},
	}
	conditions := map[string]struct {
		change       edit
		want         string
		deployedOnly bool
	}{
		"provider journal": {func(t *testing.T, tracker ktesting.ObjectTracker, _ string) {
			put(t, tracker, providerJournalFixture(t))
		}, "provider transition journal", false},
		"other provider": {func(t *testing.T, tracker ktesting.ObjectTracker, recorded string) {
			other := map[string]string{"radius": "external", "external": "radius"}[recorded]
			put(t, tracker, stageProviderRecord(other))
		}, "records TLS provider", false},
		"invalid provider": {func(t *testing.T, tracker ktesting.ObjectTracker, _ string) {
			put(t, tracker, stageProviderRecord("unknown"))
		}, `"unknown"`, false},
		// A bootstrap retry has no deployed release, and the chart admits it
		// without the record.
		"missing record": {func(t *testing.T, tracker ktesting.ObjectTracker, _ string) {
			require.NoError(t, tracker.Delete(configMaps, RadiusSystemNamespace, "ucp-config"))
		}, "ucp-config, which records the installed TLS provider, is missing", true},
		"matching provider": {func(t *testing.T, tracker ktesting.ObjectTracker, recorded string) {
			put(t, tracker, stageProviderRecord(recorded))
		}, "", false},
	}
	for name, entry := range entries {
		for condition, tc := range conditions {
			if tc.deployedOnly && !entry.deployed {
				continue
			}
			t.Run(name+"/"+condition, func(t *testing.T) {
				run, clients := entry.setup(t, tc.change)
				for _, client := range clients {
					client.ClearActions()
				}
				err := run()
				if tc.want == "" {
					require.ErrorIs(t, err, dependencyWrite)
					return
				}
				require.ErrorContains(t, err, tc.want)
				require.NotErrorIs(t, err, dependencyWrite)
				for _, client := range clients {
					for _, action := range client.Actions() {
						require.Contains(t, []string{"get", "list"}, action.GetVerb(), "%s %s", action.GetVerb(), action.GetResource())
					}
				}
			})
		}
	}
}
