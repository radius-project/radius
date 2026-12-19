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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

const loadedTrustRelease = "radius"

type loadedTrustFixture struct {
	t       *testing.T
	ca      testCA
	caSHA   string
	kube    *kubefake.Clientset
	pods    map[string][]*corev1.Pod
	servers map[string]*httptest.Server
	started time.Time

	mu sync.Mutex
	// reports holds, per UCP pod name, what that replica received and how old it is.
	reports     map[string][]fixtureReport
	aggregation map[string]string
	restarted   map[string]bool
	selfPodUID  map[string]string
	onChallenge func()
	// dropChallenge leaves the challenge undelivered and returns challengeErr.
	dropChallenge bool
	challengeErr  error
	// onObservation runs after a replica reads serverNow, before it responds.
	onObservation func()
	// now is the observer's clock; nil uses time.Now.
	now func() time.Time
}

type fixtureReport struct {
	report loadedtrust.Report
	age    time.Duration
}

func newLoadedTrustFixture(t *testing.T, ucpReplicas int) *loadedTrustFixture {
	t.Helper()
	f := &loadedTrustFixture{t: t, ca: newTestCA(t, "aggregation"), kube: kubefake.NewClientset(), pods: map[string][]*corev1.Pod{},
		servers: map[string]*httptest.Server{}, started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second),
		reports: map[string][]fixtureReport{}, aggregation: map[string]string{}, restarted: map[string]bool{}, selfPodUID: map[string]string{}}
	f.caSHA = caSHA(f.ca)
	for _, workload := range loadedTrustWorkloads {
		replicas := 1
		if workload.component == loadedtrust.ComponentUCP {
			replicas = ucpReplicas
		}
		f.addWorkload(workload.component, workload.container, replicas)
	}
	certificate := f.serving("ucp." + RadiusSystemNamespace + ".svc")
	for _, pod := range f.pods[loadedtrust.ComponentUCP] {
		name := pod.Name
		server := httptest.NewUnstartedServer(f.observer(name, string(pod.UID)))
		server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
		server.StartTLS()
		t.Cleanup(server.Close)
		f.servers[name] = server
	}
	return f
}

func (f *loadedTrustFixture) addWorkload(component, container string, replicas int) {
	ctx := f.t.Context()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: component, Namespace: RadiusSystemNamespace,
		UID: types.UID(uuid.NewString()), Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"},
		Annotations: map[string]string{helmReleaseNameAnnotation: loadedTrustRelease, helmReleaseNamespaceAnnotation: RadiusSystemNamespace}},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": component}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: component}}}}
	_, err := f.kube.AppsV1().Deployments(RadiusSystemNamespace).Create(ctx, deployment, metav1.CreateOptions{})
	require.NoError(f.t, err)
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: component + "-rs", Namespace: RadiusSystemNamespace, UID: types.UID(uuid.NewString()),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: component, UID: deployment.UID, Controller: ptr.To(true)}}}}
	_, err = f.kube.AppsV1().ReplicaSets(RadiusSystemNamespace).Create(ctx, replicaSet, metav1.CreateOptions{})
	require.NoError(f.t, err)
	for index := range replicas {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: component + "-" + string(rune('a'+index)), Namespace: RadiusSystemNamespace,
			UID: types.UID(uuid.NewString()), Labels: map[string]string{"app.kubernetes.io/name": component},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: ptr.To(true)}}},
			Spec: corev1.PodSpec{ServiceAccountName: component},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: container,
				ContainerID: "containerd://" + uuid.NewString(), State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(f.started)}}}}}}
		_, err = f.kube.CoreV1().Pods(RadiusSystemNamespace).Create(ctx, pod, metav1.CreateOptions{})
		require.NoError(f.t, err)
		f.pods[component] = append(f.pods[component], pod)
	}
}

func (f *loadedTrustFixture) serving(dnsName string) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(f.t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), DNSNames: []string{dnsName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, f.ca.cert, &key.PublicKey, f.ca.key)
	require.NoError(f.t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (f *loadedTrustFixture) report(component string, pod *corev1.Pod, provider authz.TLSProvider) loadedtrust.Report {
	report := loadedtrust.Report{SchemaVersion: loadedtrust.SchemaVersion, Component: component, Namespace: RadiusSystemNamespace,
		PodUID: string(pod.UID), BootID: uuid.NewString(), Sequence: 1, InitializedAt: f.started.Add(time.Second),
		Provider: provider, Mode: authz.ModeEnforce, Authorities: []loadedtrust.Authority{{Name: loadedtrust.AuthorityInternalComponent}}}
	if provider == authz.TLSProviderRadius {
		receivers, err := loadedtrust.ExpectedReceivers(component, "", RadiusSystemNamespace)
		require.NoError(f.t, err)
		notBefore, notAfter := f.started, f.started.Add(48*time.Hour)
		report.Authorities[0] = loadedtrust.Authority{Name: loadedtrust.AuthorityInternalComponent, Receivers: receivers,
			TrustBundleSHA256: f.caSHA, CASHA256: []string{f.caSHA}, NotBefore: &notBefore, NotAfter: &notAfter, Generation: 1}
	}
	require.NoError(f.t, report.Validate())
	return report
}

// podReport is a Radius-provider report from the component's first pod.
func (f *loadedTrustFixture) podReport(component string) loadedtrust.Report {
	return f.report(component, f.pods[component][0], authz.TLSProviderRadius)
}

// receive records report on the UCP replica at index.
func (f *loadedTrustFixture) receive(replica int, report loadedtrust.Report, age time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := f.pods[loadedtrust.ComponentUCP][replica].Name
	f.reports[name] = append(f.reports[name], fixtureReport{report: report, age: age})
}

// reportAll makes every non-UCP consumer report to alternating UCP replicas.
func (f *loadedTrustFixture) reportAll(skip ...string) {
	index := 0
	for _, workload := range loadedTrustWorkloads {
		if workload.component == loadedtrust.ComponentUCP || slices.Contains(skip, workload.component) {
			continue
		}
		for _, pod := range f.pods[workload.component] {
			f.receive(index%len(f.pods[loadedtrust.ComponentUCP]), f.report(workload.component, pod, authz.TLSProviderRadius), time.Second)
			index++
		}
	}
}

func (f *loadedTrustFixture) observer(name, podUID string) http.Handler {
	bootID := uuid.NewString()
	epochs := map[string]loadedtrust.Epoch{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The observer never receives a credential, cookie or body.
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.ContentLength > 0 {
			f.t.Errorf("observer request carried credentials or a body")
			http.Error(w, "unexpected credentials", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		now := time.Now().UTC()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case loadedtrust.EpochsPath:
			challenge := r.URL.Query().Get("challenge")
			require.NotEmpty(f.t, challenge, "each epoch registers the challenge")
			epoch := loadedtrust.Epoch{ID: uuid.NewString(), Challenge: challenge, StartedAt: now.Add(-10 * time.Minute)}
			epochs[epoch.ID] = epoch
			w.WriteHeader(http.StatusCreated)
			require.NoError(f.t, json.NewEncoder(w).Encode(epoch))
		case loadedtrust.ObservationPath:
			epoch, ok := epochs[r.URL.Query().Get("epoch")]
			if !ok || f.restarted[name] {
				http.Error(w, "unknown or expired epoch", http.StatusNotFound)
				return
			}
			self := f.report(loadedtrust.ComponentUCP, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(podUID)}}, authz.TLSProviderRadius)
			self.BootID = bootID
			observation := loadedtrust.Observation{SchemaVersion: loadedtrust.ObservationSchemaVersion, Challenge: r.URL.Query().Get("challenge"),
				Epoch: epoch, UCPPodUID: podUID, UCPBootID: bootID, ServerNow: now, Self: self, Reports: []loadedtrust.Received{}}
			if uid, ok := f.selfPodUID[name]; ok {
				observation.UCPPodUID = uid
			}
			if challenge := f.aggregation[name]; challenge != "" && challenge == observation.Challenge {
				observation.Aggregation = &loadedtrust.AggregationEvidence{Challenge: challenge, ReceivedAt: now,
					ServingLeafSHA256: "b" + f.caSHA[1:], Attribution: loadedtrust.AttributionUnattributed}
			}
			for _, received := range f.reports[name] {
				observation.Reports = append(observation.Reports, loadedtrust.Received{Report: received.report, ReceivedAt: now.Add(-received.age)})
			}
			if f.onObservation != nil {
				f.onObservation()
			}
			require.NoError(f.t, json.NewEncoder(w).Encode(observation))
		default:
			http.NotFound(w, r)
		}
	})
}

func (f *loadedTrustFixture) observe(t *testing.T, mutate func(*LoadedTrustTarget)) (LoadedTrustObservation, error) {
	t.Helper()
	target := LoadedTrustTarget{Namespace: RadiusSystemNamespace, Release: loadedTrustRelease, AggregationCA: f.ca.pem, Wait: 20 * time.Millisecond}
	if mutate != nil {
		mutate(&target)
	}
	now := f.now
	if now == nil {
		now = time.Now
	}
	observer := &loadedTrustObserver{kube: f.kube, target: target, poll: time.Millisecond, now: now,
		tunnel: func(_ context.Context, pod *corev1.Pod) (string, func(), error) {
			server, ok := f.servers[pod.Name]
			require.True(t, ok, "only UCP pods are tunneled")
			return "http://" + server.Listener.Addr().String(), func() {}, nil
		},
		challenge: func(_ context.Context, challenge string) error {
			f.mu.Lock()
			if f.dropChallenge {
				defer f.mu.Unlock()
				return f.challengeErr
			}
			// The Kubernetes Service delivers the challenge to the last replica.
			f.aggregation[f.pods[loadedtrust.ComponentUCP][len(f.pods[loadedtrust.ComponentUCP])-1].Name] = challenge
			hook := f.onChallenge
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			return nil
		}}
	return observer.observe(t.Context())
}

func caSHA(ca testCA) string {
	return fmt.Sprintf("%x", sha256.Sum256(ca.cert.Raw))
}

// findConsumer returns the first consumer row for component.
func findConsumer(observation LoadedTrustObservation, component string) LoadedTrustConsumer {
	for _, consumer := range observation.Consumers {
		if consumer.Component == component {
			return consumer
		}
	}
	return LoadedTrustConsumer{}
}

func consumerState(observation LoadedTrustObservation, component string) string {
	return findConsumer(observation, component).State
}

func TestObserveLoadedTrust_HAUnion(t *testing.T) {
	t.Parallel()
	f := newLoadedTrustFixture(t, 2)
	f.reportAll()
	// Reports from pods that are not inventoried are ignored.
	stranger := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uuid.NewString())}}
	f.receive(0, f.report(loadedtrust.ComponentApplicationsRP, stranger, authz.TLSProviderRadius), time.Second)

	observation, err := f.observe(t, nil)
	require.NoError(t, err)
	require.True(t, observation.Complete, "%+v", observation.Consumers)
	// One row per role, the engine included: the chart always installs it.
	var components []string
	for _, consumer := range observation.Consumers {
		components = append(components, consumer.Component)
	}
	require.ElementsMatch(t, []string{loadedtrust.ComponentApplicationsRP, loadedtrust.ComponentEngine, loadedtrust.ComponentController,
		loadedtrust.ComponentDynamicRP, loadedtrust.ComponentUCP, loadedtrust.ComponentUCP}, components)
	require.Len(t, observation.Replicas, 2)
	for _, consumer := range observation.Consumers {
		require.Equal(t, LoadedTrustReported, consumer.State, consumer.Component)
		require.NotEqual(t, stranger.UID, consumer.PodUID)
	}
	// The Service delivered the aggregation challenge to the last UCP replica only.
	for _, replica := range observation.Replicas {
		require.NotEmpty(t, replica.ServingLeafSHA256)
		if replica.PodUID == f.pods[loadedtrust.ComponentUCP][1].UID {
			require.NotNil(t, replica.Aggregation)
			require.Equal(t, loadedtrust.AttributionUnattributed, replica.Aggregation.Attribution)
		} else {
			require.Nil(t, replica.Aggregation)
		}
	}

	otherSHA := caSHA(newTestCA(t, "other"))
	for _, consumer := range observation.Consumers {
		require.True(t, AuthoritiesContainCA(f.caSHA)(consumer))
		require.False(t, AuthoritiesExcludeCA(f.caSHA)(consumer))
		require.True(t, AuthoritiesExcludeCA(otherSHA)(consumer))
		require.False(t, AuthoritiesContainCA(otherSHA)(consumer))
		require.False(t, AuthoritiesExcludeCA("not-a-fingerprint")(consumer))
	}
}

// TestObserveLoadedTrust_AggregationUnavailable returns as soon as every consumer has
// reported and the API server has definitively answered a challenge that left no
// evidence, but keeps waiting while the answer may be transient.
func TestObserveLoadedTrust_AggregationUnavailable(t *testing.T) {
	t.Parallel()
	resource := schema.GroupResource{Group: "api.ucp.dev"}
	for name, tt := range map[string]struct {
		err   error
		waits bool
	}{
		"answered but not recorded": {nil, false},
		"forbidden":                 {apierrors.NewForbidden(resource, "", errors.New("denied")), false},
		"API service missing":       {apierrors.NewNotFound(resource, ""), false},
		"API service unavailable":   {apierrors.NewServiceUnavailable("unavailable"), true},
		"throttled":                 {apierrors.NewTooManyRequests("slow down", 1), true},
		"transport failure":         {errors.New("connection refused"), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLoadedTrustFixture(t, 1)
			f.reportAll()
			f.dropChallenge, f.challengeErr = true, tt.err
			const wait = 2 * time.Second
			started := time.Now()
			observation, err := f.observe(t, func(target *LoadedTrustTarget) { target.Wait = wait })
			require.NoError(t, err)
			require.True(t, observation.Complete)
			require.Nil(t, observation.Replicas[0].Aggregation)
			if tt.waits {
				require.GreaterOrEqual(t, time.Since(started), wait-50*time.Millisecond)
			} else {
				require.Less(t, time.Since(started), wait/2)
			}
		})
	}
}

func TestObserveLoadedTrust_Inventory(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		skip    []string
		mutate  func(*loadedTrustFixture)
		missing string
		state   string
	}{
		"trust-only controller missing": {skip: []string{loadedtrust.ComponentController}, missing: loadedtrust.ComponentController, state: LoadedTrustMissing},
		// No deployment-engine release carries the producer yet, so the engine is missing.
		"engine without producer": {skip: []string{loadedtrust.ComponentEngine}, missing: loadedtrust.ComponentEngine, state: LoadedTrustMissing},
		"stale": {skip: []string{loadedtrust.ComponentDynamicRP}, missing: loadedtrust.ComponentDynamicRP, state: LoadedTrustStale,
			mutate: func(f *loadedTrustFixture) {
				f.receive(0, f.podReport(loadedtrust.ComponentDynamicRP), 2*time.Minute)
			}},
		"external": {skip: []string{loadedtrust.ComponentApplicationsRP}, missing: loadedtrust.ComponentApplicationsRP, state: LoadedTrustExternal,
			mutate: func(f *loadedTrustFixture) {
				f.receive(0, f.report(loadedtrust.ComponentApplicationsRP, f.pods[loadedtrust.ComponentApplicationsRP][0], authz.TLSProviderExternal), time.Second)
			}},
		"predates container": {skip: []string{loadedtrust.ComponentController}, missing: loadedtrust.ComponentController, state: LoadedTrustPredatesContainer,
			mutate: func(f *loadedTrustFixture) {
				report := f.podReport(loadedtrust.ComponentController)
				report.InitializedAt = f.started.Add(-time.Minute)
				f.receive(0, report, time.Second)
			}},
		"ambiguous boots": {skip: []string{loadedtrust.ComponentController}, missing: loadedtrust.ComponentController, state: LoadedTrustAmbiguous,
			mutate: func(f *loadedTrustFixture) {
				pod := f.pods[loadedtrust.ComponentController][0]
				f.receive(0, f.report(loadedtrust.ComponentController, pod, authz.TLSProviderRadius), time.Second)
				f.receive(1, f.report(loadedtrust.ComponentController, pod, authz.TLSProviderRadius), time.Second)
			}},
		"same sequence, different trust": {skip: []string{loadedtrust.ComponentController}, missing: loadedtrust.ComponentController, state: LoadedTrustAmbiguous,
			mutate: func(f *loadedTrustFixture) {
				report := f.podReport(loadedtrust.ComponentController)
				f.receive(0, report, time.Second)
				report.Authorities = slices.Clone(report.Authorities)
				report.Authorities[0].Generation++
				f.receive(1, report, time.Second)
			}},
		"no controller pod": {missing: loadedtrust.ComponentController, state: LoadedTrustAbsent,
			mutate: func(f *loadedTrustFixture) {
				require.NoError(f.t, f.kube.CoreV1().Pods(RadiusSystemNamespace).Delete(f.t.Context(), f.pods[loadedtrust.ComponentController][0].Name, metav1.DeleteOptions{}))
			}},
		"desired replica shortfall": {missing: loadedtrust.ComponentDynamicRP, state: LoadedTrustAbsent,
			mutate: func(f *loadedTrustFixture) {
				deployment, err := f.kube.AppsV1().Deployments(RadiusSystemNamespace).Get(f.t.Context(), loadedtrust.ComponentDynamicRP, metav1.GetOptions{})
				require.NoError(f.t, err)
				deployment.Spec.Replicas = ptr.To[int32](2)
				_, err = f.kube.AppsV1().Deployments(RadiusSystemNamespace).Update(f.t.Context(), deployment, metav1.UpdateOptions{})
				require.NoError(f.t, err)
			}},
		"wrong component": {skip: []string{loadedtrust.ComponentDynamicRP}, missing: loadedtrust.ComponentDynamicRP, state: LoadedTrustMissing,
			mutate: func(f *loadedTrustFixture) {
				f.receive(0, f.report(loadedtrust.ComponentApplicationsRP, f.pods[loadedtrust.ComponentDynamicRP][0], authz.TLSProviderRadius), time.Second)
			}},
		"not running": {missing: loadedtrust.ComponentApplicationsRP, state: LoadedTrustUnobservable,
			mutate: func(f *loadedTrustFixture) {
				pod := f.pods[loadedtrust.ComponentApplicationsRP][0].DeepCopy()
				pod.Status.Phase, pod.Status.ContainerStatuses[0].State = corev1.PodPending, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}
				_, err := f.kube.CoreV1().Pods(RadiusSystemNamespace).UpdateStatus(f.t.Context(), pod, metav1.UpdateOptions{})
				require.NoError(f.t, err)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLoadedTrustFixture(t, 2)
			f.reportAll(tt.skip...)
			if tt.mutate != nil {
				tt.mutate(f)
			}
			observation, err := f.observe(t, nil)
			require.NoError(t, err)
			require.False(t, observation.Complete)
			require.Equal(t, tt.state, consumerState(observation, tt.missing))
			// Evidence predicates never affirm a consumer that did not report, whatever its cached report says.
			otherSHA := caSHA(newTestCA(t, "other"))
			for _, consumer := range observation.Consumers {
				if consumer.State != LoadedTrustReported {
					require.False(t, AuthoritiesContainCA(f.caSHA)(consumer))
					require.False(t, AuthoritiesExcludeCA(otherSHA)(consumer))
				}
			}
		})
	}
}

func TestObserveLoadedTrust_LatestSequence(t *testing.T) {
	t.Parallel()
	for _, older := range []int{0, 1} {
		t.Run(fmt.Sprintf("older on replica %d", older), func(t *testing.T) {
			t.Parallel()
			f := newLoadedTrustFixture(t, 2)
			f.reportAll(loadedtrust.ComponentController)
			report := f.podReport(loadedtrust.ComponentController)
			report.Sequence = 10
			f.receive(older, report, time.Second)
			// The later report is older by receipt age but carries the next sequence and a rotated CA.
			rotated := caSHA(newTestCA(t, "rotated"))
			report.Authorities = slices.Clone(report.Authorities)
			report.Sequence, report.Authorities[0].Generation = 11, 2
			report.Authorities[0].CASHA256 = []string{rotated}
			f.receive(1-older, report, 2*time.Second)

			observation, err := f.observe(t, nil)
			require.NoError(t, err)
			require.True(t, observation.Complete)
			controller := findConsumer(observation, loadedtrust.ComponentController)
			require.Equal(t, uint64(11), controller.Report.Sequence)
			require.True(t, AuthoritiesContainCA(rotated)(controller))
			require.True(t, AuthoritiesExcludeCA(f.caSHA)(controller))
		})
	}
}

// TestObserveLoadedTrust_ElapsedTime advances the observer's clock while a response is
// in transit or while it rechecks the inventory: a receipt that was valid when read must
// not count once it is stale or its authority has expired by the time the observation
// is returned.
func TestObserveLoadedTrust_ElapsedTime(t *testing.T) {
	t.Parallel()
	changes := map[string]func(*loadedtrust.Report, *time.Duration){
		"receipt crosses the freshness bound": func(_ *loadedtrust.Report, age *time.Duration) {
			*age = loadedtrust.FreshnessBound - time.Second
		},
		"authority expires": func(report *loadedtrust.Report, _ *time.Duration) {
			notAfter := time.Now().UTC().Add(time.Second)
			report.Authorities[0].NotAfter = &notAfter
		},
	}
	for name, change := range changes {
		for _, transit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/transit=%t", name, transit), func(t *testing.T) {
				t.Parallel()
				f := newLoadedTrustFixture(t, 1)
				f.reportAll(loadedtrust.ComponentController)
				report, age := f.podReport(loadedtrust.ComponentController), time.Second
				change(&report, &age)
				f.receive(0, report, age)
				var skew atomic.Int64
				f.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
				if transit {
					// Each response takes two seconds to arrive after UCP reads serverNow.
					f.onObservation = func() { skew.Add(int64(2 * time.Second)) }
				} else {
					var lists atomic.Int32
					f.kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
						// The second inventory starts after the last observation was read.
						if lists.Add(1) == int32(len(loadedTrustWorkloads))+1 {
							skew.Store(int64(2 * time.Second))
						}
						return false, nil, nil
					})
				}

				observation, err := f.observe(t, nil)
				require.NoError(t, err)
				require.False(t, observation.Complete)
				require.NotEqual(t, LoadedTrustReported, consumerState(observation, loadedtrust.ComponentController))
			})
		}
	}
}

func TestObserveLoadedTrust_PodChurn(t *testing.T) {
	t.Parallel()
	updateController := func(change func(*corev1.Pod)) func(*testing.T, *loadedTrustFixture) {
		return func(t *testing.T, f *loadedTrustFixture) {
			f.onChallenge = func() {
				pod, err := f.kube.CoreV1().Pods(RadiusSystemNamespace).Get(t.Context(), f.pods[loadedtrust.ComponentController][0].Name, metav1.GetOptions{})
				require.NoError(t, err)
				change(pod)
				_, err = f.kube.CoreV1().Pods(RadiusSystemNamespace).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
		}
	}
	for name, tt := range map[string]struct {
		ucpReplicas int
		setup       func(*testing.T, *loadedTrustFixture)
	}{
		"restart": {1, updateController(func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].RestartCount++ })},
		"container": {1, updateController(func(pod *corev1.Pod) {
			pod.Status.ContainerStatuses[0].ContainerID = "containerd://" + uuid.NewString()
		})},
		"replacement": {1, func(t *testing.T, f *loadedTrustFixture) {
			f.onChallenge = func() {
				f.onChallenge = nil
				pod := f.pods[loadedtrust.ComponentDynamicRP][0].DeepCopy()
				require.NoError(t, f.kube.CoreV1().Pods(RadiusSystemNamespace).Delete(t.Context(), pod.Name, metav1.DeleteOptions{}))
				pod.UID, pod.ResourceVersion = types.UID(uuid.NewString()), ""
				_, err := f.kube.CoreV1().Pods(RadiusSystemNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
			}
		}},
		"UCP restart": {2, func(_ *testing.T, f *loadedTrustFixture) {
			f.restarted[f.pods[loadedtrust.ComponentUCP][1].Name] = true
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLoadedTrustFixture(t, tt.ucpReplicas)
			f.reportAll()
			tt.setup(t, f)
			_, err := f.observe(t, nil)
			require.ErrorIs(t, err, errLoadedTrustInventoryChanged)
		})
	}
}

func TestObserveLoadedTrust_InnerTLS(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		setup  func(*testing.T, *loadedTrustFixture)
		target func(*testing.T, *LoadedTrustTarget)
		err    string
	}{
		"wrong CA": {
			target: func(t *testing.T, target *LoadedTrustTarget) { target.AggregationCA = newTestCA(t, "other").pem },
			err:    "loaded-trust observer request failed",
		},
		"wrong DNS name": {
			setup: func(_ *testing.T, f *loadedTrustFixture) {
				for _, server := range f.servers {
					server.TLS.Certificates = []tls.Certificate{f.serving("ucp.other.svc")}
				}
			},
			err: "loaded-trust observer request failed",
		},
		"pod UID mismatch": {
			setup: func(_ *testing.T, f *loadedTrustFixture) {
				f.selfPodUID[f.pods[loadedtrust.ComponentUCP][0].Name] = uuid.NewString()
			},
			err: "different pod",
		},
		"no trust anchors": {target: func(_ *testing.T, target *LoadedTrustTarget) { target.AggregationCA = nil }, err: "aggregation trust anchors"},
		"no release":       {target: func(_ *testing.T, target *LoadedTrustTarget) { target.Release = "" }, err: "requires a namespace and release"},
		"engine Deployment deleted": {
			setup: func(t *testing.T, f *loadedTrustFixture) {
				require.NoError(t, f.kube.AppsV1().Deployments(RadiusSystemNamespace).Delete(t.Context(), loadedtrust.ComponentEngine, metav1.DeleteOptions{}))
			},
			err: "failed to read bicep-de Deployment",
		},
		"foreign deployment": {target: func(_ *testing.T, target *LoadedTrustTarget) { target.Release = "other" }, err: "not owned by Helm release"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLoadedTrustFixture(t, 1)
			if tt.setup != nil {
				tt.setup(t, f)
			}
			var target func(*LoadedTrustTarget)
			if tt.target != nil {
				target = func(target *LoadedTrustTarget) { tt.target(t, target) }
			}
			_, err := f.observe(t, target)
			require.ErrorContains(t, err, tt.err)
		})
	}
}
