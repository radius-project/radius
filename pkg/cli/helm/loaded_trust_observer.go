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
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	"github.com/radius-project/radius/pkg/authz/mtls"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Loaded-trust consumer states. Only LoadedTrustReported counts toward a complete observation.
const (
	LoadedTrustReported = "reported"
	// LoadedTrustMissing means no UCP replica holds a report for the pod since the epoch.
	// A deployment engine without the loaded-trust producer is always missing.
	LoadedTrustMissing = "missing"
	// LoadedTrustStale means the latest report is older than loadedtrust.FreshnessBound
	// when the observation is returned.
	LoadedTrustStale = "stale"
	// LoadedTrustExpired means the reported authority is outside its validity window
	// when the observation is returned.
	LoadedTrustExpired = "expired"
	// LoadedTrustExternal means the pod reports operator-managed transport, never Radius trust.
	LoadedTrustExternal = "external"
	// LoadedTrustPredatesContainer means the reporting process started before the running container.
	LoadedTrustPredatesContainer = "predates-container"
	// LoadedTrustAmbiguous means replicas hold reports from different processes for one pod,
	// or different reports with the same sequence.
	LoadedTrustAmbiguous = "ambiguous"
	// LoadedTrustUnobservable means the pod is not running, so its trust cannot be observed.
	LoadedTrustUnobservable = "unobservable"
	// LoadedTrustAbsent means the Deployment wants more replicas than it has pods. A role
	// always wants at least one, so a role scaled to zero is never complete.
	LoadedTrustAbsent = "absent"
)

var (
	// errLoadedTrustInventoryChanged asks the caller to observe again from the start.
	errLoadedTrustInventoryChanged = errors.New("loaded-trust consumers changed during observation; observe again")

	// loadedTrustWorkloads are the Helm-owned Deployments that load internal trust and
	// their container names. The controller is trust-only: it has no serving certificate.
	loadedTrustWorkloads = []struct{ component, container string }{
		{loadedtrust.ComponentUCP, "ucp"},
		{loadedtrust.ComponentApplicationsRP, "applications-rp"},
		{loadedtrust.ComponentDynamicRP, "dynamic-rp"},
		{loadedtrust.ComponentController, "controller"},
		{loadedtrust.ComponentEngine, "de"},
	}
)

const (
	loadedTrustDefaultWait = 75 * time.Second
	loadedTrustPoll        = 5 * time.Second
	maxObservationBytes    = 4 << 20
)

// LoadedTrustTarget selects the installation to observe.
type LoadedTrustTarget struct {
	Namespace string
	Release   string
	// AggregationCA is the selected anchor set for UCP's aggregation serving certificate.
	// The observer verifies ucp.<namespace>.svc against it; nothing else is trusted.
	AggregationCA []byte
	// Wait bounds how long the observer waits for every consumer to report. Zero uses 75 seconds.
	Wait time.Duration
}

// LoadedTrustConsumer is what one inventoried pod has loaded, as received by UCP.
// It is self-reported and covers only the pod's outbound client trust of UCP, not the
// trust its own server applies to inbound clients.
type LoadedTrustConsumer struct {
	Component    string
	PodName      string
	PodUID       types.UID
	ContainerID  string
	RestartCount int32
	StartedAt    time.Time
	State        string
	Report       *loadedtrust.Report
	// Age is how old the report was by the receiving UCP replica's clock.
	Age time.Duration
}

// LoadedTrustReplica is what the observer saw on one UCP replica's observer listener.
type LoadedTrustReplica struct {
	PodUID types.UID
	BootID string
	// ServingLeafSHA256 is the aggregation serving leaf the observer listener presented.
	ServingLeafSHA256 string
	// Aggregation is post-switch evidence that some Kubernetes API server replica
	// delivered a request on a connection that presented ServingLeafSHA256. The
	// connection may predate the switch, so it does not date a handshake. It is
	// unattributed and says nothing about trust any API server held before the observation.
	Aggregation *loadedtrust.AggregationEvidence
}

// LoadedTrustObservation is the inventory-complete view of loaded trust. It does not
// decide anything; callers apply a predicate.
type LoadedTrustObservation struct {
	Consumers []LoadedTrustConsumer
	Replicas  []LoadedTrustReplica
	// Complete is true only when every inventoried pod has a fresh Radius report.
	Complete bool
}

// LoadedTrustPredicate tests one consumer's reported authorities.
type LoadedTrustPredicate func(LoadedTrustConsumer) bool

// AuthoritiesContainCA holds when the consumer reported fresh Radius trust and every
// authority it reported trusts the CA.
func AuthoritiesContainCA(caSHA256 string) LoadedTrustPredicate {
	return authoritiesTrust(caSHA256, true)
}

// AuthoritiesExcludeCA holds when the consumer reported fresh Radius trust and no
// authority it reported trusts the CA.
func AuthoritiesExcludeCA(caSHA256 string) LoadedTrustPredicate {
	return authoritiesTrust(caSHA256, false)
}

func authoritiesTrust(caSHA256 string, want bool) LoadedTrustPredicate {
	return func(consumer LoadedTrustConsumer) bool {
		return consumer.State == LoadedTrustReported && mtls.ValidFingerprint(caSHA256) &&
			consumer.Report != nil && len(consumer.Report.Authorities) > 0 &&
			!slices.ContainsFunc(consumer.Report.Authorities, func(authority loadedtrust.Authority) bool {
				return slices.Contains(authority.CASHA256, caSHA256) != want
			})
	}
}

// ObserveLoadedTrust reads what every Radius component pod has loaded. Kubernetes
// credentials authenticate only inventory reads, the exact-pod port-forward tunnel and
// one aggregated discovery request; workloads receive no token or credential. The only
// workload authorization is create pods/portforward in the Radius namespace.
func ObserveLoadedTrust(ctx context.Context, config *rest.Config, target LoadedTrustTarget) (LoadedTrustObservation, error) {
	if config == nil {
		return LoadedTrustObservation{}, errors.New("loaded-trust observation requires a Kubernetes configuration")
	}
	config, kube, err := noRedirectKubeClient(config)
	if err != nil {
		return LoadedTrustObservation{}, err
	}
	tunnel := func(ctx context.Context, pod *corev1.Pod) (string, func(), error) {
		return openPodProofPortForward(ctx, config, TLSProofTarget{Namespace: pod.Namespace, PodName: pod.Name,
			PodUID: pod.UID, ContainerName: "ucp", Port: loadedtrust.ObserverPort})
	}
	challenge := func(ctx context.Context, challenge string) error {
		// Group discovery is served by UCP through the authenticating proxy; the response is irrelevant.
		return kube.Discovery().RESTClient().Get().AbsPath("/apis/api.ucp.dev/v1alpha3").
			Param(loadedtrust.AggregationChallengeParameter, challenge).Do(ctx).Error()
	}
	return (&loadedTrustObserver{kube: kube, tunnel: tunnel, challenge: challenge, target: target,
		poll: loadedTrustPoll, now: time.Now}).observe(ctx)
}

type loadedTrustObserver struct {
	kube      kubernetes.Interface
	tunnel    func(context.Context, *corev1.Pod) (string, func(), error)
	challenge func(context.Context, string) error
	target    LoadedTrustTarget
	poll      time.Duration
	now       func() time.Time
}

type inventoriedPod struct {
	component string
	// pod is empty for a desired replica that has no pod.
	pod          *corev1.Pod
	absent       bool
	containerID  string
	restartCount int32
	startedAt    time.Time
	running      bool
}

type replicaState struct {
	pod     inventoriedPod
	epoch   loadedtrust.Epoch
	bootID  string
	leaf    string
	current *loadedtrust.Observation
	// readAt is when the observer sent the request that returned current, by its own
	// clock. UCP read serverNow after that, so aging from readAt is conservative.
	readAt time.Time
}

func (o *loadedTrustObserver) observe(ctx context.Context) (LoadedTrustObservation, error) {
	var result LoadedTrustObservation
	target := o.target
	if len(validation.IsDNS1123Label(target.Namespace)) != 0 || target.Release == "" {
		return result, errors.New("loaded-trust observation requires a namespace and release")
	}
	if _, _, err := mtls.TrustBundleDigest(target.AggregationCA, o.now()); err != nil {
		return result, fmt.Errorf("invalid aggregation trust anchors: %w", err)
	}
	wait := target.Wait
	if wait <= 0 {
		wait = loadedTrustDefaultWait
	}
	before, err := o.inventory(ctx)
	if err != nil {
		return result, err
	}
	replicas := []*replicaState{}
	for _, pod := range before {
		if pod.component == loadedtrust.ComponentUCP && pod.running {
			replicas = append(replicas, &replicaState{pod: pod})
		}
	}
	if len(replicas) == 0 {
		return result, errors.New("no running UCP replica to observe")
	}
	// Each epoch registers the challenge, so UCP records aggregation evidence for it alone.
	challenge := uuid.NewString()
	for _, replica := range replicas {
		if err := o.request(ctx, replica, http.MethodPost, loadedtrust.EpochsPath, url.Values{"challenge": {challenge}}, &replica.epoch); err != nil {
			return result, err
		}
	}
	deadline := o.now().Add(wait)
	for {
		// The challenge only adds evidence. If the API server rejects or cannot deliver it,
		// aggregation stays unobserved, which callers must treat as unproven.
		answered := challengeAnswered(o.challenge(ctx, challenge))
		for _, replica := range replicas {
			query := url.Values{"epoch": {replica.epoch.ID}, "challenge": {challenge}}
			var observation loadedtrust.Observation
			// Age the snapshot from before the request, so transit and decoding count.
			sentAt := o.now()
			if err := o.request(ctx, replica, http.MethodGet, loadedtrust.ObservationPath, query, &observation); err != nil {
				return result, err
			}
			if err := checkObservation(observation, replica, challenge); err != nil {
				return result, err
			}
			replica.bootID, replica.current, replica.readAt = observation.UCPBootID, &observation, sentAt
		}
		result = evaluateLoadedTrust(before, replicas, o.now())
		aggregated := slices.ContainsFunc(replicas, func(replica *replicaState) bool { return replica.current.Aggregation != nil })
		// UCP records a challenge before answering it, so once the API server has answered,
		// replicas read afterwards hold any evidence there will be and waiting cannot help.
		if (result.Complete && (aggregated || answered)) || !o.now().Add(o.poll).Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return LoadedTrustObservation{}, ctx.Err()
		case <-time.After(o.poll):
		}
	}
	after, err := o.inventory(ctx)
	if err != nil {
		return LoadedTrustObservation{}, err
	}
	if !sameInventory(before, after) {
		return LoadedTrustObservation{}, errLoadedTrustInventoryChanged
	}
	// Reports age while other replicas and the inventory are read; judge them as of now.
	return evaluateLoadedTrust(before, replicas, o.now()), nil
}

// challengeAnswered reports whether the API server definitively answered the challenge.
// Transport failures, throttling and server errors may be transient, so the observer
// keeps resending the challenge until it is answered or the wait ends.
func challengeAnswered(err error) bool {
	if err == nil {
		return true
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError && code != http.StatusTooManyRequests
}

func checkObservation(observation loadedtrust.Observation, replica *replicaState, challenge string) error {
	pod := string(replica.pod.pod.UID)
	switch {
	case observation.SchemaVersion != loadedtrust.ObservationSchemaVersion:
		return errors.New("UCP returned an unsupported loaded-trust observation schema")
	case observation.Challenge != challenge || observation.Epoch != replica.epoch || replica.epoch.Challenge != challenge:
		return errors.New("UCP observation does not answer this epoch and challenge")
	case observation.UCPPodUID != pod || observation.Self.PodUID != pod || observation.Self.Component != loadedtrust.ComponentUCP:
		return errors.New("UCP observation came from a different pod than the port-forward target")
	case replica.bootID != "" && observation.UCPBootID != replica.bootID:
		return errLoadedTrustInventoryChanged
	case observation.Self.BootID != observation.UCPBootID:
		return errors.New("UCP self report does not belong to the observed process")
	case observation.Aggregation != nil && (observation.Aggregation.Challenge != challenge ||
		observation.Aggregation.Attribution != loadedtrust.AttributionUnattributed ||
		observation.Aggregation.ReceivedAt.Before(replica.epoch.StartedAt)):
		return errors.New("UCP returned aggregation evidence outside this observation")
	}
	if err := observation.Self.Validate(); err != nil {
		return fmt.Errorf("invalid UCP self report: %w", err)
	}
	for _, received := range observation.Reports {
		if received.ReceivedAt.Before(replica.epoch.StartedAt) || received.ReceivedAt.After(observation.ServerNow) {
			return errors.New("UCP returned a report outside this observation")
		}
		if err := received.Report.Validate(); err != nil {
			return fmt.Errorf("invalid loaded-trust report: %w", err)
		}
	}
	return nil
}

// evaluateLoadedTrust judges each inventoried pod as of at, by the observer's clock.
// Receipt ages and authority validity are measured on each UCP replica's clock, plus
// the observer time elapsed since that replica was read.
func evaluateLoadedTrust(pods []inventoriedPod, replicas []*replicaState, at time.Time) LoadedTrustObservation {
	result := LoadedTrustObservation{Complete: true}
	for _, replica := range replicas {
		result.Replicas = append(result.Replicas, LoadedTrustReplica{PodUID: replica.pod.pod.UID, BootID: replica.bootID,
			ServingLeafSHA256: replica.leaf, Aggregation: replica.current.Aggregation})
	}
	type candidate struct {
		report loadedtrust.Report
		age    time.Duration
		now    time.Time
	}
	for _, pod := range pods {
		consumer := LoadedTrustConsumer{Component: pod.component, PodName: pod.pod.Name, PodUID: pod.pod.UID,
			ContainerID: pod.containerID, RestartCount: pod.restartCount, StartedAt: pod.startedAt, State: LoadedTrustMissing}
		var candidates []candidate
		for _, replica := range replicas {
			observation := replica.current
			elapsed := max(at.Sub(replica.readAt), 0)
			now := observation.ServerNow.Add(elapsed)
			if pod.component == loadedtrust.ComponentUCP {
				if replica.pod.pod.UID == pod.pod.UID {
					candidates = append(candidates, candidate{observation.Self, elapsed, now})
				}
				continue
			}
			for _, received := range observation.Reports {
				if received.Report.Component == pod.component && received.Report.PodUID == string(pod.pod.UID) {
					candidates = append(candidates, candidate{received.Report, now.Sub(received.ReceivedAt), now})
				}
			}
		}
		switch {
		case pod.absent:
			consumer.State = LoadedTrustAbsent
		case !pod.running:
			consumer.State = LoadedTrustUnobservable
		case len(candidates) == 0:
		default:
			// Within one process the highest sequence is the latest report, whichever
			// replica received it; equal sequences must carry the same report.
			latest := 0
			for index, next := range candidates {
				current := candidates[latest]
				switch {
				case next.report.BootID != candidates[0].report.BootID:
					consumer.State = LoadedTrustAmbiguous
				case next.report.Sequence > current.report.Sequence:
					latest = index
				case next.report.Sequence == current.report.Sequence && !reflect.DeepEqual(next.report, current.report):
					consumer.State = LoadedTrustAmbiguous
				case next.report.Sequence == current.report.Sequence && next.age < current.age:
					latest = index
				}
			}
			selected := candidates[latest]
			consumer.Report, consumer.Age = &selected.report, selected.age
			authority := selected.report.Authorities[0]
			switch {
			case consumer.State == LoadedTrustAmbiguous:
			case selected.report.Provider != authz.TLSProviderRadius:
				consumer.State = LoadedTrustExternal
			case selected.report.InitializedAt.Before(pod.startedAt):
				consumer.State = LoadedTrustPredatesContainer
			case consumer.Age > loadedtrust.FreshnessBound:
				consumer.State = LoadedTrustStale
			case selected.now.Before(*authority.NotBefore) || selected.now.After(*authority.NotAfter):
				consumer.State = LoadedTrustExpired
			default:
				consumer.State = LoadedTrustReported
			}
		}
		result.Complete = result.Complete && consumer.State == LoadedTrustReported
		result.Consumers = append(result.Consumers, consumer)
	}
	return result
}

// inventory lists every non-terminal pod of the Helm-owned component Deployments,
// independent of what was reported, plus an absent entry for each desired replica
// beyond them. Every Deployment is required: the chart always installs all of them.
func (o *loadedTrustObserver) inventory(ctx context.Context) ([]inventoriedPod, error) {
	namespace, release := o.target.Namespace, o.target.Release
	var pods []inventoriedPod
	for _, workload := range loadedTrustWorkloads {
		deployment, err := o.kube.AppsV1().Deployments(namespace).Get(ctx, workload.component, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("failed to read %s Deployment: %w", workload.component, err)
		}
		if !helmOwned(deployment, namespace, release) || deployment.Spec.Template.Spec.ServiceAccountName != workload.component {
			return nil, fmt.Errorf("%s Deployment is not owned by Helm release %q", workload.component, release)
		}
		selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
		if err != nil || selector.Empty() {
			return nil, fmt.Errorf("%s Deployment has no usable selector", workload.component)
		}
		list, err := o.kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return nil, err
		}
		desired := 1
		if deployment.Spec.Replicas != nil {
			desired = max(int(*deployment.Spec.Replicas), 1)
		}
		for index := range list.Items {
			pod := &list.Items[index]
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			owned, err := o.ownedBy(ctx, pod, deployment.UID)
			if err != nil {
				return nil, err
			}
			if !owned {
				continue
			}
			entry := inventoriedPod{component: workload.component, pod: pod}
			for _, status := range pod.Status.ContainerStatuses {
				if status.Name != workload.container {
					continue
				}
				entry.containerID, entry.restartCount = status.ContainerID, status.RestartCount
				if status.State.Running != nil && status.ContainerID != "" && pod.DeletionTimestamp == nil &&
					pod.Status.Phase == corev1.PodRunning && pod.Spec.ServiceAccountName == workload.component {
					entry.running, entry.startedAt = true, status.State.Running.StartedAt.UTC()
				}
			}
			pods = append(pods, entry)
			desired--
		}
		for range desired {
			pods = append(pods, inventoriedPod{component: workload.component, pod: &corev1.Pod{}, absent: true})
		}
	}
	slices.SortFunc(pods, func(a, b inventoriedPod) int {
		if a.component != b.component {
			return strings.Compare(a.component, b.component)
		}
		return strings.Compare(string(a.pod.UID), string(b.pod.UID))
	})
	return pods, nil
}

func (o *loadedTrustObserver) ownedBy(ctx context.Context, pod *corev1.Pod, deployment types.UID) (bool, error) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" || owner.APIVersion != "apps/v1" {
		return false, nil
	}
	replicaSet, err := o.kube.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, errLoadedTrustInventoryChanged
	}
	if err != nil {
		return false, err
	}
	workload := metav1.GetControllerOf(replicaSet)
	return replicaSet.UID == owner.UID && workload != nil && workload.Kind == "Deployment" && workload.UID == deployment, nil
}

func sameInventory(before, after []inventoriedPod) bool {
	return slices.EqualFunc(before, after, func(a, b inventoriedPod) bool {
		return a.component == b.component && a.pod.UID == b.pod.UID && a.absent == b.absent && a.containerID == b.containerID &&
			a.restartCount == b.restartCount && a.running == b.running && a.startedAt.Equal(b.startedAt)
	})
}

// request opens a fresh exact-pod tunnel, verifies UCP's aggregation serving certificate
// and sends a request with no body, credentials or cookies.
func (o *loadedTrustObserver) request(ctx context.Context, replica *replicaState, method, path string, query url.Values, into any) error {
	origin, stop, err := o.tunnel(ctx, replica.pod.pod)
	if err != nil {
		return err
	}
	defer stop()
	address, err := url.Parse(origin)
	if err != nil || address.Host == "" {
		return errors.New("invalid loaded-trust observer tunnel")
	}
	client, leaf := loadedTrustObserverClient(o.target.AggregationCA, o.target.Namespace)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := url.URL{Scheme: "https", Host: address.Host, Path: path, RawQuery: query.Encode()}
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("loaded-trust observer request failed: %w", err)
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusNotFound && path == loadedtrust.ObservationPath:
		// UCP forgets epochs when it restarts.
		return errLoadedTrustInventoryChanged
	case method == http.MethodPost && response.StatusCode != http.StatusCreated,
		method == http.MethodGet && response.StatusCode != http.StatusOK:
		return fmt.Errorf("loaded-trust observer returned status %d", response.StatusCode)
	}
	if replica.leaf != "" && *leaf != replica.leaf {
		return errLoadedTrustInventoryChanged
	}
	replica.leaf = *leaf
	decoder := json.NewDecoder(io.LimitReader(response.Body, maxObservationBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("invalid loaded-trust observer response: %w", err)
	}
	return nil
}

// loadedTrustObserverClient trusts only the selected aggregation anchors for exactly
// ucp.<namespace>.svc. It carries no credentials, proxy, cookies or redirects.
func loadedTrustObserverClient(anchors []byte, namespace string) (*http.Client, *string) {
	name := "ucp." + namespace + ".svc"
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(anchors)
	leaf := new(string)
	config := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: name,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
				return errors.New("loaded-trust observer chain is unverified")
			}
			cert := state.PeerCertificates[0]
			if !slices.Equal(cert.DNSNames, []string{name}) || len(cert.URIs) != 0 || len(cert.IPAddresses) != 0 || len(cert.EmailAddresses) != 0 {
				return errors.New("loaded-trust observer certificate has an unexpected identity")
			}
			sum := sha256.Sum256(cert.Raw)
			*leaf = hex.EncodeToString(sum[:])
			return nil
		}}
	transport := &http.Transport{Proxy: nil, TLSClientConfig: config, DisableKeepAlives: true, ForceAttemptHTTP2: false,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, MaxResponseHeaderBytes: 16 << 10}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, leaf
}
