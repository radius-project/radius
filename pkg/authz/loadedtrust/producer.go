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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// heartbeat is the longest a producer waits between reports.
	heartbeat = 30 * time.Second
	// pollInterval is how often a producer checks its Source for a new generation.
	pollInterval = 2 * time.Second
	// sendTimeout bounds one send, including its response, well inside FreshnessBound.
	sendTimeout = 10 * time.Second
	// maxRetryDelay caps the backoff after failed sends at the heartbeat, so a
	// recovered UCP hears from every producer within one heartbeat.
	maxRetryDelay = heartbeat
)

// ProducerOptions configure one process's loaded-trust producer.
type ProducerOptions struct {
	Component     string
	Authorization authz.Options
	// PodUID is the Downward API pod UID (mtls.PodUIDEnv).
	PodUID string
	Now    func() time.Time
}

// Producer describes the trust anchors its process's outbound internal transport
// has loaded now. With the Radius provider it reads the same shared Source that
// mtls.NewClientTransport verifies receivers with.
type Producer struct {
	component     string
	namespace     string
	provider      authz.TLSProvider
	mode          authz.Mode
	podUID        string
	bootID        string
	initializedAt time.Time
	receivers     []string
	source        *mtls.Source
	now           func() time.Time

	mu       sync.Mutex
	sequence uint64
}

// NewProducer returns nil and no error when authorization is off: Off reports nothing.
func NewProducer(options ProducerOptions) (*Producer, error) {
	authorization := options.Authorization
	mode := authorization.EffectiveMode()
	if mode == authz.ModeOff {
		return nil, nil
	}
	if err := authorization.ValidateTLSProvider(); err != nil {
		return nil, err
	}
	if !mtls.ValidUUID(options.PodUID) {
		return nil, fmt.Errorf("loaded-trust reporting requires %s to be a canonical pod UID", mtls.PodUIDEnv)
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	p := &Producer{component: options.Component, namespace: authorization.Namespace, provider: authorization.EffectiveTLSProvider(),
		mode: mode, podUID: options.PodUID, bootID: uuid.NewString(), now: now}
	if p.provider == authz.TLSProviderRadius {
		receivers, err := ExpectedReceivers(options.Component, authorization.TrustDomain, authorization.Namespace)
		if err != nil {
			return nil, err
		}
		source, err := mtls.SharedClientTrustSource(authorization)
		if err != nil {
			return nil, err
		}
		p.receivers, p.source = receivers, source
	}
	p.initializedAt = now().UTC().Truncate(time.Second)
	if _, err := p.Report(); err != nil {
		return nil, err
	}
	return p, nil
}

// Report snapshots the loaded trust now with the next sequence number.
func (p *Producer) Report() (Report, error) {
	authority := Authority{Name: AuthorityInternalComponent}
	if p.source != nil {
		loaded, err := p.source.LoadedAuthority()
		if err != nil {
			return Report{}, fmt.Errorf("failed to read loaded trust: %w", err)
		}
		notBefore, notAfter := loaded.NotBefore, loaded.NotAfter
		authority.Receivers = p.receivers
		authority.TrustBundleSHA256 = loaded.TrustBundleSHA256
		authority.CASHA256 = loaded.CASHA256
		authority.NotBefore, authority.NotAfter = &notBefore, &notAfter
		authority.Generation = loaded.Generation
	}
	p.mu.Lock()
	p.sequence++
	sequence := p.sequence
	p.mu.Unlock()
	report := Report{SchemaVersion: SchemaVersion, Component: p.component, Namespace: p.namespace, PodUID: p.podUID,
		BootID: p.bootID, Sequence: sequence, InitializedAt: p.initializedAt, Provider: p.provider, Mode: p.mode,
		Authorities: []Authority{authority}}
	return report, report.Validate()
}

// Sender delivers one encoded report.
type Sender func(ctx context.Context, report []byte) error

// Run sends a report at start, whenever the Source's generation changes, after a
// failed or timed-out send, and at least every heartbeat, until ctx ends. Retries
// back off exponentially with jitter, so replicas do not overwhelm a restarted UCP.
// Failures are logged and never affect business traffic.
func (p *Producer) Run(ctx context.Context, send Sender) {
	p.run(ctx, send, pollInterval, heartbeat, sendTimeout)
}

func (p *Producer) run(ctx context.Context, send Sender, poll, heartbeat, timeout time.Duration) {
	logger := ucplog.FromContextOrDiscard(ctx)
	var (
		lastGeneration uint64
		lastSent       time.Time
		pending        = true
		failures       int
		retryAt        time.Time
	)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		report, err := p.Report()
		if err != nil {
			logger.Error(err, "Failed to snapshot loaded trust")
			pending = true
		} else {
			generation := report.Authorities[0].Generation
			due := pending || generation != lastGeneration || p.now().Sub(lastSent) >= heartbeat
			if due && !p.now().Before(retryAt) {
				data, err := report.Encode()
				if err == nil {
					sendCtx, cancel := context.WithTimeout(ctx, timeout)
					err = send(sendCtx, data)
					cancel()
				}
				if err != nil {
					failures++
					delay := retryDelay(poll, failures, jitter)
					logger.Info("Failed to send loaded-trust report; retrying", "error", err.Error(), "retryIn", delay.String())
					pending, retryAt = true, p.now().Add(delay)
				} else {
					pending, lastGeneration, lastSent, failures, retryAt = false, generation, p.now(), 0, time.Time{}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// retryDelay is the wait before retry number failures: poll doubled per earlier
// failure, capped at maxRetryDelay, then jittered into its upper half.
func retryDelay(poll time.Duration, failures int, jitter func(time.Duration) time.Duration) time.Duration {
	delay := poll
	for range failures - 1 {
		if delay >= maxRetryDelay/2 {
			delay = maxRetryDelay
			break
		}
		delay *= 2
	}
	delay = min(delay, maxRetryDelay)
	return delay - jitter(delay/2)
}

// jitter returns a uniformly random duration in [0, limit].
func jitter(limit time.Duration) time.Duration {
	return rand.N(limit + 1)
}

// NewHTTPSender posts reports to UCP's internal listener through client, which must
// be the component's existing UCP business client. Like internal identity receipts,
// only the direct internal endpoint ucp.<namespace>.svc:9444 is accepted, with HTTPS
// for the Radius provider and HTTP for the external provider.
func NewHTTPSender(authorization authz.Options, client *http.Client, endpoint string) (Sender, error) {
	if err := authorization.ValidateTLSProvider(); err != nil {
		return nil, err
	}
	origin, ok := mtls.DirectInternalUCPOrigin(authorization, endpoint)
	if !ok || client == nil {
		return nil, errors.New("loaded-trust reporting requires the direct internal UCP connection")
	}
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client = &noRedirects
	target := origin + mtls.LoadedTrustReportPath
	return func(ctx context.Context, report []byte) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(report))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		if response.StatusCode != http.StatusNoContent {
			return fmt.Errorf("UCP rejected the loaded-trust report with status %d", response.StatusCode)
		}
		return nil
	}, nil
}
