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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz/mtls"
)

const (
	// ObserverPort is the UCP container port of the loopback-only observer listener.
	// No Service, NetworkPolicy or containerPort declares it; it is reachable only
	// through the Kubernetes pods/portforward subresource.
	ObserverPort = 9446
	// EpochsPath starts an observation epoch.
	EpochsPath = "/v1/epochs"
	// ObservationPath returns the reports received since an epoch started.
	ObservationPath = "/v1/observation"
	// ObservationSchemaVersion is the observation response schema.
	ObservationSchemaVersion = 1
	// FreshnessBound is the oldest report, by UCP's own clock, an observer may accept.
	FreshnessBound = 90 * time.Second
	// AttributionUnattributed states that some API server delivered a post-epoch request
	// on a connection that presented the recorded leaf, without identifying which replica.
	AttributionUnattributed = "unattributed"

	maxEpochs = 16
	epochTTL  = 15 * time.Minute
)

// AggregationChallengeParameter is the query parameter an observer sets on an
// aggregated request so UCP can record which serving certificate answered it.
const AggregationChallengeParameter = "radiusLoadedTrustChallenge"

// Epoch is the start of one observation on UCP's clock. Its challenge is the only
// one the aggregation recorder accepts for it.
type Epoch struct {
	ID        string    `json:"epochId"`
	Challenge string    `json:"challenge"`
	StartedAt time.Time `json:"startedAt"`
}

// AggregationEvidence records the first post-epoch aggregated request carrying a
// challenge that the Kubernetes API server delivered to this UCP replica, and the
// serving leaf its connection presented. The connection may predate the epoch, so it
// does not date a handshake. It is unattributed: it cannot identify or enumerate API
// server replicas and proves nothing about trust before the switch.
type AggregationEvidence struct {
	Challenge         string    `json:"challenge"`
	ReceivedAt        time.Time `json:"receivedAt"`
	ServingLeafSHA256 string    `json:"servingLeafSha256"`
	Attribution       string    `json:"attribution"`
}

// Observation is one UCP replica's answer to an observer.
type Observation struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Challenge     string               `json:"challenge"`
	Epoch         Epoch                `json:"epoch"`
	UCPPodUID     string               `json:"ucpPodUid"`
	UCPBootID     string               `json:"ucpBootId"`
	ServerNow     time.Time            `json:"serverNow"`
	Self          Report               `json:"self"`
	Aggregation   *AggregationEvidence `json:"aggregation,omitempty"`
	Reports       []Received           `json:"reports"`
}

// AggregationRecorder remembers challenge-tagged aggregated requests, but only for
// challenges the loopback observer registered, so ordinary API traffic cannot fill it.
type AggregationRecorder struct {
	mu     sync.Mutex
	now    func() time.Time
	source *mtls.Source
	// expected holds at most maxEpochs registered challenges.
	expected map[string]*expectation
	// registrations orders expectations for eviction.
	registrations uint64
}

type expectation struct {
	registeredAt time.Time
	order        uint64
	evidence     *AggregationEvidence
}

// NewAggregationRecorder returns a recorder that records nothing until
// SetServingSource names the aggregation listener's serving Source.
func NewAggregationRecorder(now func() time.Time) *AggregationRecorder {
	if now == nil {
		now = time.Now
	}
	return &AggregationRecorder{now: now, expected: map[string]*expectation{}}
}

// expect registers challenge, evicting expired and then the oldest registrations.
func (a *AggregationRecorder) expect(challenge string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now().UTC()
	for key, entry := range a.expected {
		if now.Sub(entry.registeredAt) > epochTTL {
			delete(a.expected, key)
		}
	}
	if _, exists := a.expected[challenge]; exists {
		return
	}
	for len(a.expected) >= maxEpochs {
		oldest := ""
		for key, entry := range a.expected {
			if oldest == "" || entry.order < a.expected[oldest].order {
				oldest = key
			}
		}
		delete(a.expected, oldest)
	}
	a.registrations++
	a.expected[challenge] = &expectation{registeredAt: now, order: a.registrations}
}

// SetServingSource binds the recorder to the aggregation listener's serving Source.
func (a *AggregationRecorder) SetServingSource(source *mtls.Source) {
	a.mu.Lock()
	a.source = source
	a.mu.Unlock()
}

// Middleware records a challenge only when an observer epoch registered it, authenticated
// reports the request as delivered by the Kubernetes authenticating proxy and the
// connection was served by the aggregation serving Source. Anything else records nothing.
func (a *AggregationRecorder) Middleware(authenticated func(*http.Request) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if values, ok := r.URL.Query()[AggregationChallengeParameter]; ok && len(values) == 1 && mtls.ValidUUID(values[0]) && authenticated(r) {
				a.record(r, values[0])
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (a *AggregationRecorder) record(r *http.Request, challenge string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.source == nil {
		return
	}
	entry, ok := a.expected[challenge]
	if !ok || entry.evidence != nil {
		return
	}
	served, ok := a.source.ServedConnection(r)
	if !ok {
		return
	}
	entry.evidence = &AggregationEvidence{Challenge: challenge, ReceivedAt: a.now().UTC(),
		ServingLeafSHA256: served.LeafSHA256, Attribution: AttributionUnattributed}
}

func (a *AggregationRecorder) lookup(challenge string, since time.Time) *AggregationEvidence {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.expected[challenge]
	if !ok || entry.evidence == nil || entry.evidence.ReceivedAt.Before(since) || a.now().UTC().Sub(entry.evidence.ReceivedAt) > epochTTL {
		return nil
	}
	evidence := *entry.evidence
	return &evidence
}

type observer struct {
	store       *Store
	self        *Producer
	aggregation *AggregationRecorder
	mu          sync.Mutex
	// epochs are in start order.
	epochs []Epoch
}

// NewObserver returns the read-only observer handler for UCP's own producer self.
// It exposes report metadata, CA fingerprints and leaf fingerprints only, never
// keys, tokens or certificates.
func NewObserver(store *Store, self *Producer, aggregation *AggregationRecorder) (http.Handler, error) {
	if store == nil || self == nil || aggregation == nil {
		return nil, errors.New("loaded-trust observer requires a store, a self producer and an aggregation recorder")
	}
	o := &observer{store: store, self: self, aggregation: aggregation}
	mux := http.NewServeMux()
	mux.HandleFunc(EpochsPath, o.startEpoch)
	mux.HandleFunc(ObservationPath, o.observe)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.ContentLength > 0 || r.Header.Get("Authorization") != "" {
			http.Error(w, "observer requests carry no body or credentials", http.StatusBadRequest)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func (o *observer) startEpoch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	if len(query) != 1 || len(query["challenge"]) != 1 || !mtls.ValidUUID(query.Get("challenge")) {
		http.Error(w, "one canonical challenge is required", http.StatusBadRequest)
		return
	}
	o.aggregation.expect(query.Get("challenge"))
	now := o.self.now().UTC()
	epoch := Epoch{ID: uuid.NewString(), Challenge: query.Get("challenge"), StartedAt: now}
	o.mu.Lock()
	o.epochs = slices.DeleteFunc(o.epochs, func(existing Epoch) bool { return now.Sub(existing.StartedAt) > epochTTL })
	if len(o.epochs) >= maxEpochs {
		o.epochs = slices.Delete(o.epochs, 0, len(o.epochs)-maxEpochs+1)
	}
	o.epochs = append(o.epochs, epoch)
	o.mu.Unlock()
	writeJSON(w, http.StatusCreated, epoch)
}

func (o *observer) observe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	if len(query) != 2 || len(query["epoch"]) != 1 || len(query["challenge"]) != 1 ||
		!mtls.ValidUUID(query.Get("epoch")) || !mtls.ValidUUID(query.Get("challenge")) {
		http.Error(w, "one canonical epoch and challenge are required", http.StatusBadRequest)
		return
	}
	o.mu.Lock()
	index := slices.IndexFunc(o.epochs, func(epoch Epoch) bool { return epoch.ID == query.Get("epoch") })
	var epoch Epoch
	if index >= 0 {
		epoch = o.epochs[index]
	}
	o.mu.Unlock()
	if index < 0 {
		// A UCP restart forgets epochs, so the observer must start again.
		http.Error(w, "unknown or expired epoch", http.StatusNotFound)
		return
	}
	if epoch.Challenge != query.Get("challenge") {
		http.Error(w, "the challenge does not belong to this epoch", http.StatusBadRequest)
		return
	}
	self, err := o.self.Report()
	if err != nil {
		http.Error(w, "UCP loaded trust unavailable", http.StatusServiceUnavailable)
		return
	}
	// Snapshot first and read the clock last, so nothing in the response is after serverNow.
	reports := o.store.Since(epoch.StartedAt)
	aggregation := o.aggregation.lookup(query.Get("challenge"), epoch.StartedAt)
	now := o.self.now().UTC()
	if now.Sub(epoch.StartedAt) > epochTTL {
		http.Error(w, "unknown or expired epoch", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, Observation{SchemaVersion: ObservationSchemaVersion, Challenge: query.Get("challenge"),
		Epoch: epoch, UCPPodUID: o.self.podUID, UCPBootID: o.self.bootID, ServerNow: now, Self: self,
		Aggregation: aggregation, Reports: reports})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// ServeObserver serves handler on a loopback address with source's serving
// certificate until ctx ends. Any address that is not a loopback IP is refused,
// so the listener is never reachable by pod IP or through a Service.
func ServeObserver(ctx context.Context, address string, source *mtls.Source, handler http.Handler) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("loaded-trust observer address %q must be a loopback IP", address)
	}
	if source == nil {
		return errors.New("loaded-trust observer requires the aggregation serving source")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		MaxHeaderBytes:    8 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		TLSConfig:         source.ServerConfigFrom(&tls.Config{MinVersion: tls.VersionTLS12}),
	}
	source.GuardServingGeneration(server)
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	err = server.ServeTLS(listener, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
