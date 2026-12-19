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

package loadedtrust

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/stretchr/testify/require"
)

func newTestObserver(t *testing.T, store *Store, recorder *AggregationRecorder, now func() time.Time) http.Handler {
	t.Helper()
	ca := newTestCA(t)
	self, err := NewProducer(ProducerOptions{Component: ComponentUCP, Authorization: radiusOptions(t, ca.pem), PodUID: testPodUID, Now: now})
	require.NoError(t, err)
	handler, err := NewObserver(store, self, recorder)
	require.NoError(t, err)
	return handler
}

func serve(handler http.Handler, method, target string, edit func(*http.Request)) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	if edit != nil {
		edit(request)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// startEpoch starts an epoch that registers a new challenge.
func startEpoch(t *testing.T, handler http.Handler) Epoch {
	t.Helper()
	challenge := uuid.NewString()
	response := serve(handler, http.MethodPost, epochTarget(challenge), nil)
	require.Equal(t, http.StatusCreated, response.Code)
	var epoch Epoch
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &epoch))
	require.Equal(t, challenge, epoch.Challenge)
	return epoch
}

func epochTarget(challenge string) string {
	return EpochsPath + "?challenge=" + challenge
}

func observationTarget(epochID, challenge string) string {
	return ObservationPath + "?epoch=" + epochID + "&challenge=" + challenge
}

func TestObserver(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	store := NewStore(clock)
	handler := newTestObserver(t, store, NewAggregationRecorder(clock), clock)
	_, cas := caFingerprints(t, newTestCA(t).pem)

	stale := validReport(t, ComponentController, cas)
	require.NoError(t, store.Put(stale, "leaf"))
	now = now.Add(time.Second)
	epoch := startEpoch(t, handler)
	fresh := validReport(t, ComponentDynamicRP, cas)
	fresh.PodUID = "2c1f5b0e-2a4b-4d1e-9f3a-0b7e5c2d8a11"
	require.NoError(t, store.Put(fresh, "leaf"))

	challenge := epoch.Challenge
	response := serve(handler, http.MethodGet, observationTarget(epoch.ID, challenge), nil)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.NotContains(t, response.Body.String(), "BEGIN", "observations carry no certificates or keys")
	var observation Observation
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &observation))
	require.Equal(t, challenge, observation.Challenge)
	require.Equal(t, ComponentUCP, observation.Self.Component)
	require.Nil(t, observation.Aggregation)
	require.Len(t, observation.Reports, 1, "only reports received after the epoch started count")
	require.Equal(t, ComponentDynamicRP, observation.Reports[0].Report.Component)

	t.Run("an epoch from before a restart is unknown", func(t *testing.T) {
		restarted := newTestObserver(t, store, NewAggregationRecorder(clock), clock)
		response := serve(restarted, http.MethodGet, observationTarget(epoch.ID, challenge), nil)
		require.Equal(t, http.StatusNotFound, response.Code)
	})

	rejected := map[string]struct {
		method, target string
		edit           func(*http.Request)
		status         int
	}{
		"credentials": {http.MethodPost, epochTarget(challenge), func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") }, http.StatusBadRequest},
		"body": {http.MethodPost, epochTarget(challenge), func(r *http.Request) {
			r.Body, r.ContentLength = http.NoBody, 2
		}, http.StatusBadRequest},
		"GET epochs":                   {http.MethodGet, epochTarget(challenge), nil, http.StatusMethodNotAllowed},
		"epoch without challenge":      {http.MethodPost, EpochsPath, nil, http.StatusBadRequest},
		"epoch with invalid challenge": {http.MethodPost, epochTarget("not-a-uuid"), nil, http.StatusBadRequest},
		"epoch with extra parameter":   {http.MethodPost, epochTarget(challenge) + "&x=1", nil, http.StatusBadRequest},
		"another epoch's challenge":    {http.MethodGet, observationTarget(epoch.ID, uuid.NewString()), nil, http.StatusBadRequest},
		"POST observation":             {http.MethodPost, observationTarget(epoch.ID, challenge), nil, http.StatusMethodNotAllowed},
		"missing challenge":            {http.MethodGet, ObservationPath + "?epoch=" + epoch.ID, nil, http.StatusBadRequest},
		"extra parameter":              {http.MethodGet, observationTarget(epoch.ID, challenge) + "&x=1", nil, http.StatusBadRequest},
		"uppercase epoch":              {http.MethodGet, observationTarget(strings.ToUpper(epoch.ID), challenge), nil, http.StatusBadRequest},
		"report route absent":          {http.MethodPost, mtls.LoadedTrustReportPath, nil, http.StatusNotFound},
	}
	for name, tc := range rejected {
		require.Equal(t, tc.status, serve(handler, tc.method, tc.target, tc.edit).Code, name)
	}

	t.Run("a report received while observing is never after serverNow", func(t *testing.T) {
		base := time.Now().UTC()
		concurrent := NewStore(func() time.Time { return base.Add(time.Second) })
		var arrive func()
		racing := newTestObserver(t, concurrent, NewAggregationRecorder(clock), func() time.Time {
			if arrive != nil {
				arrive()
			}
			return base
		})
		epoch := startEpoch(t, racing)
		// The report arrives while the observation is read, racing UCP's clock read.
		arrive = func() { require.NoError(t, concurrent.Put(fresh, "leaf")) }
		response := serve(racing, http.MethodGet, observationTarget(epoch.ID, epoch.Challenge), nil)
		require.Equal(t, http.StatusOK, response.Code)
		var observation Observation
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &observation))
		for _, received := range observation.Reports {
			require.False(t, received.ReceivedAt.After(observation.ServerNow))
		}
	})

	t.Run("epochs are bounded", func(t *testing.T) {
		bounded := newTestObserver(t, NewStore(clock), NewAggregationRecorder(clock), clock)
		first := startEpoch(t, bounded)
		for range maxEpochs {
			now = now.Add(time.Millisecond)
			startEpoch(t, bounded)
		}
		response := serve(bounded, http.MethodGet, observationTarget(first.ID, first.Challenge), nil)
		require.Equal(t, http.StatusNotFound, response.Code, "the oldest epoch is evicted")
	})
}

// servingSource returns a serving-only Source for ucp.radius-system.svc and its CA.
func servingSource(t *testing.T) (*mtls.Source, testCA) {
	t.Helper()
	ca := newTestCA(t)
	dir := t.TempDir()
	ca.writeServing(t, dir, "ucp.radius-system.svc")
	source, err := mtls.NewCertificateSource(dir)
	require.NoError(t, err)
	return source, ca
}

// startTLSServer serves handler with a serving-only Source for ucp.radius-system.svc
// and returns the Source, its URL and a client that trusts it.
func startTLSServer(t *testing.T, wrap func(*mtls.Source, http.Handler) http.Handler) (*mtls.Source, string, *http.Client) {
	t.Helper()
	source, ca := servingSource(t)
	server := httptest.NewUnstartedServer(wrap(source, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	server.TLS = source.ServerConfigFrom(&tls.Config{MinVersion: tls.VersionTLS12})
	source.GuardServingGeneration(server.Config)
	server.StartTLS()
	t.Cleanup(server.Close)
	return source, server.URL, trustingClient(ca)
}

func trustingClient(ca testCA) *http.Client {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.pem)
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "ucp.radius-system.svc", MinVersion: tls.VersionTLS12}}}
}

func TestAggregationRecorder(t *testing.T) {
	t.Parallel()
	recorder := NewAggregationRecorder(nil)
	authenticated := true
	source, url, client := startTLSServer(t, func(_ *mtls.Source, next http.Handler) http.Handler {
		return recorder.Middleware(func(*http.Request) bool { return authenticated })(next)
	})
	get := func(query string) {
		t.Helper()
		response, err := client.Get(url + "/apis/api.ucp.dev/v1alpha3?" + query)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
	}
	since := time.Now().UTC().Add(-time.Second)

	// expect registers a challenge, as the loopback observer does when an epoch starts.
	expect := func() string {
		challenge := uuid.NewString()
		recorder.expect(challenge)
		return challenge
	}

	unbound := expect()
	get(AggregationChallengeParameter + "=" + unbound)
	require.Nil(t, recorder.lookup(unbound, since), "nothing is recorded before the serving Source is bound")

	recorder.SetServingSource(source)
	unregistered := uuid.NewString()
	get(AggregationChallengeParameter + "=" + unregistered)
	require.Nil(t, recorder.lookup(unregistered, since), "challenges no observer registered record nothing")

	recorded := expect()
	get(AggregationChallengeParameter + "=" + recorded)
	evidence := recorder.lookup(recorded, since)
	require.NotNil(t, evidence)
	require.Equal(t, AttributionUnattributed, evidence.Attribution)
	require.Len(t, evidence.ServingLeafSHA256, 64)
	require.Nil(t, recorder.lookup(recorded, time.Now().UTC().Add(time.Minute)), "evidence before the epoch does not count")

	authenticated = false
	anonymous := expect()
	get(AggregationChallengeParameter + "=" + anonymous)
	require.Nil(t, recorder.lookup(anonymous, since), "unauthenticated requests record nothing")
	authenticated = true

	twice := expect()
	get(AggregationChallengeParameter + "=" + twice + "&" + AggregationChallengeParameter + "=" + twice)
	require.Nil(t, recorder.lookup(twice, since), "repeated challenges record nothing")

	other := NewAggregationRecorder(nil)
	other.expect(recorded)
	otherSource, _, _ := startTLSServer(t, func(_ *mtls.Source, next http.Handler) http.Handler { return next })
	other.SetServingSource(otherSource)
	request := httptest.NewRequest(http.MethodGet, "/?"+AggregationChallengeParameter+"="+recorded, nil)
	other.Middleware(func(*http.Request) bool { return true })(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), request)
	require.Nil(t, other.lookup(recorded, since), "a connection the Source did not serve records nothing")

	// UCP's internal listener shares the application handler, recorder included, but
	// serves its connections from another Source, so it cannot leave evidence.
	_, internalURL, internalClient := startTLSServer(t, func(_ *mtls.Source, next http.Handler) http.Handler {
		return recorder.Middleware(func(*http.Request) bool { return true })(next)
	})
	internal := expect()
	response, err := internalClient.Get(internalURL + "/apis/api.ucp.dev/v1alpha3?" + AggregationChallengeParameter + "=" + internal)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Nil(t, recorder.lookup(internal, since), "another listener's TLS connection records nothing")
}

// TestAggregationRecorder_Bounded shows that only observer-registered challenges occupy
// the recorder: unregistered traffic cannot displace them, and registrations are capped.
func TestAggregationRecorder_Bounded(t *testing.T) {
	t.Parallel()
	recorder := NewAggregationRecorder(nil)
	source, url, client := startTLSServer(t, func(_ *mtls.Source, next http.Handler) http.Handler {
		return recorder.Middleware(func(*http.Request) bool { return true })(next)
	})
	recorder.SetServingSource(source)
	get := func(challenge string) {
		t.Helper()
		response, err := client.Get(url + "/apis/api.ucp.dev/v1alpha3?" + AggregationChallengeParameter + "=" + challenge)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
	}
	since := time.Now().UTC().Add(-time.Second)

	registered := uuid.NewString()
	recorder.expect(registered)
	for range 4 * maxEpochs {
		get(uuid.NewString())
	}
	get(registered)
	require.NotNil(t, recorder.lookup(registered, since), "unregistered traffic cannot crowd out a registered challenge")

	for range maxEpochs {
		recorder.expect(uuid.NewString())
	}
	require.Len(t, recorder.expected, maxEpochs)
	require.Nil(t, recorder.lookup(registered, since), "the oldest registration is evicted")
}

func TestServeObserver(t *testing.T) {
	t.Parallel()
	source, ca := servingSource(t)

	for _, address := range []string{"0.0.0.0:0", ":0", "localhost:0"} {
		require.Error(t, ServeObserver(t.Context(), address, source, http.NotFoundHandler()), address)
	}
	require.Error(t, ServeObserver(t.Context(), "127.0.0.1:0", nil, http.NotFoundHandler()))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- ServeObserver(ctx, address, source, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
	}()
	client := trustingClient(ca)
	require.Eventually(t, func() bool {
		response, err := client.Get("https://" + address + "/")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusNoContent
	}, 5*time.Second, 10*time.Millisecond)

	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	for _, ip := range nonLoopbackIPs(t) {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), port), 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
		}
		require.Error(t, err, "the observer is not reachable on %s", ip)
	}
	cancel()
	require.NoError(t, <-done)
}

func nonLoopbackIPs(t *testing.T) []net.IP {
	t.Helper()
	addresses, err := net.InterfaceAddrs()
	require.NoError(t, err)
	var ips []net.IP
	for _, address := range addresses {
		if network, ok := address.(*net.IPNet); ok && !network.IP.IsLoopback() && network.IP.To4() != nil {
			ips = append(ips, network.IP)
		}
	}
	return ips
}
