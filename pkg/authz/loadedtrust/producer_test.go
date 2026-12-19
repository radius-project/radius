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
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/stretchr/testify/require"
)

func TestNewProducer(t *testing.T) {
	t.Parallel()
	producer, err := NewProducer(ProducerOptions{Component: ComponentController, Authorization: authz.Options{Mode: authz.ModeOff}, PodUID: testPodUID})
	require.NoError(t, err)
	require.Nil(t, producer, "Off reports nothing")

	ca := newTestCA(t)
	options := radiusOptions(t, ca.pem)
	_, err = NewProducer(ProducerOptions{Component: ComponentController, Authorization: options, PodUID: "pod"})
	require.Error(t, err, "a non-UUID pod UID is rejected")
	_, err = NewProducer(ProducerOptions{Component: "worker", Authorization: options, PodUID: testPodUID})
	require.Error(t, err, "unknown components are rejected")

	producer, err = NewProducer(ProducerOptions{Component: ComponentController, Authorization: options, PodUID: testPodUID})
	require.NoError(t, err)
	report, err := producer.Report()
	require.NoError(t, err)
	digest, cas := caFingerprints(t, ca.pem)
	require.Equal(t, digest, report.Authorities[0].TrustBundleSHA256)
	require.Equal(t, cas, report.Authorities[0].CASHA256)
	require.Equal(t, []string{"spiffe://radius.internal/ns/radius-system/sa/ucp"}, report.Authorities[0].Receivers)
	next, err := producer.Report()
	require.NoError(t, err)
	require.Greater(t, next.Sequence, report.Sequence)

	external := authz.Options{Mode: authz.ModeDryRun, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace}
	producer, err = NewProducer(ProducerOptions{Component: ComponentDynamicRP, Authorization: external, PodUID: testPodUID})
	require.NoError(t, err)
	report, err = producer.Report()
	require.NoError(t, err)
	require.Empty(t, report.Authorities[0].CASHA256, "external reports carry no Radius CA")
}

func TestProducerRun(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	options := radiusOptions(t, ca.pem)
	producer, err := NewProducer(ProducerOptions{Component: ComponentApplicationsRP, Authorization: options, PodUID: testPodUID})
	require.NoError(t, err)

	var (
		mu      sync.Mutex
		sent    []Report
		stalled atomic.Bool
	)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		producer.run(ctx, func(sendCtx context.Context, data []byte) error {
			if stalled.CompareAndSwap(false, true) {
				// UCP accepts the first connection but never answers.
				<-sendCtx.Done()
				return sendCtx.Err()
			}
			mu.Lock()
			defer mu.Unlock()
			report, err := DecodeReport(data)
			require.NoError(t, err)
			sent = append(sent, report)
			return nil
		}, 5*time.Millisecond, time.Hour, 10*time.Millisecond)
	}()
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(sent)
	}
	require.Eventually(t, func() bool { return count() == 1 }, 5*time.Second, 5*time.Millisecond, "a stalled send times out and is retried")
	// Every loop iteration snapshots a report, so the sequence counts iterations.
	iterations := func() uint64 {
		producer.mu.Lock()
		defer producer.mu.Unlock()
		return producer.sequence
	}
	after := iterations() + 3
	require.Eventually(t, func() bool { return iterations() >= after }, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, count(), "an unchanged generation is not resent before the heartbeat")

	rotated := newTestCA(t)
	require.NoError(t, os.WriteFile(filepath.Join(options.CADirectory, mtls.CAFile), append(ca.pem, rotated.pem...), 0o600))
	require.Eventually(t, func() bool { return count() == 2 }, 5*time.Second, 5*time.Millisecond, "a new generation is sent")
	mu.Lock()
	require.Greater(t, sent[1].Authorities[0].Generation, sent[0].Authorities[0].Generation)
	require.Len(t, sent[1].Authorities[0].CASHA256, 2)
	mu.Unlock()
	cancel()
	<-done
}

func TestRetryDelay(t *testing.T) {
	t.Parallel()
	none := func(time.Duration) time.Duration { return 0 }
	full := func(limit time.Duration) time.Duration { return limit }
	for failures, want := range map[int]time.Duration{
		1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second, 4: 16 * time.Second,
		5: maxRetryDelay, 6: maxRetryDelay, 1000: maxRetryDelay,
	} {
		require.Equal(t, want, retryDelay(pollInterval, failures, none), failures)
		require.Equal(t, want/2, retryDelay(pollInterval, failures, full), failures)
	}
	for range 100 {
		delay := retryDelay(pollInterval, 3, jitter)
		require.True(t, delay >= 4*time.Second && delay <= 8*time.Second, delay)
	}
}

func TestProducerRunBacksOff(t *testing.T) {
	t.Parallel()
	producer, err := NewProducer(ProducerOptions{Component: ComponentApplicationsRP, Authorization: radiusOptions(t, newTestCA(t).pem), PodUID: testPodUID})
	require.NoError(t, err)
	var attempts atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	producer.run(ctx, func(context.Context, []byte) error {
		attempts.Add(1)
		return errors.New("UCP unavailable")
	}, time.Millisecond, time.Hour, time.Second)
	// Retrying every poll would make about 200 attempts; doubling delays make about 10.
	require.Greater(t, attempts.Load(), int32(2))
	require.Less(t, attempts.Load(), int32(20))
}

func TestNewHTTPSender(t *testing.T) {
	t.Parallel()
	radius := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderRadius, Namespace: testNamespace}
	external := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace}
	for name, tc := range map[string]struct {
		options  authz.Options
		endpoint string
	}{
		"kubernetes connection": {radius, "/apis/api.ucp.dev/v1alpha3"},
		"aggregation listener":  {radius, "https://ucp.radius-system.svc:443/apis/api.ucp.dev/v1alpha3"},
		"plain HTTP for radius": {radius, "http://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"},
		"TLS for external":      {external, "https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"},
		"other namespace":       {radius, "https://ucp.default.svc:9444/apis/api.ucp.dev/v1alpha3"},
		"query":                 {radius, "https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3?x=1"},
	} {
		_, err := NewHTTPSender(tc.options, http.DefaultClient, tc.endpoint)
		require.Error(t, err, name)
	}

	var path string
	status := http.StatusConflict
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if status == http.StatusFound {
			http.Redirect(w, r, "/elsewhere", status)
			return
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}}
	send, err := NewHTTPSender(external, client, "http://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3")
	require.NoError(t, err)
	require.Error(t, send(t.Context(), []byte("{}")), "only 204 is success")
	require.Equal(t, mtls.LoadedTrustReportPath, path)
	status = http.StatusFound
	require.Error(t, send(t.Context(), []byte("{}")), "redirects are not followed")
	require.Equal(t, mtls.LoadedTrustReportPath, path)
	status = http.StatusNoContent
	require.NoError(t, send(t.Context(), []byte("{}")))
}
