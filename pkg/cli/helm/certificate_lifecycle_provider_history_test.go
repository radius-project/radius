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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func caRewritePin(t *testing.T, w *certificateExecutionWriter) providerCARewrite {
	t.Helper()
	journal, err := w.store.kube.CoreV1().ConfigMaps(w.store.namespace).Get(t.Context(), rotationJournalName, metav1.GetOptions{})
	require.NoError(t, err)
	return providerCARewrite{JournalUID: journal.UID, PriorResourceVersion: journal.ResourceVersion,
		PriorSHA256: certificateJournalSHA256(journal.Data[rotationJournalKey])}
}

func TestCAJournalRewriteForExternalProvider(t *testing.T) {
	t.Parallel()
	w := completedLifecycleFixture(t)
	before, err := w.store.aggregationTransitionSnapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, rotationComponentsAndAggregation, before.Scope)
	pin, id := caRewritePin(t, w), uuid.NewString()

	require.NoError(t, w.store.rewriteCAJournal(t.Context(), id, pin, nil))
	journal, state := storedCAJournal(t, w.store)
	require.Equal(t, pin.JournalUID, journal.UID, "the rewrite keeps the UID that trust annotations name")
	require.Equal(t, "external", state.Provider)
	require.NotContains(t, state.Planes, "internal")
	require.Empty(t, state.Consumers)
	require.Equal(t, w.state.Planes, state.ProviderHistory.PriorPlanes, "history keeps both prior planes")
	require.Equal(t, w.state.Consumers, state.ProviderHistory.PriorConsumers)
	require.Equal(t, w.state.Execution.ServingSecret, state.Execution.ServingSecret)
	require.Equal(t, w.state.Execution.FinalReleaseVersion, state.Execution.FinalReleaseVersion)
	for _, resource := range state.Execution.Resources {
		require.Equal(t, "aggregation", resource.Plane)
	}

	// The rewritten journal is still a valid completed lifecycle for later operations.
	require.NoError(t, w.store.checkCertificateLifecycleRecovery(t.Context(), journal))
	after, err := w.store.aggregationTransitionSnapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, rotationAggregationOnly, after.Scope)
	after.Scope = before.Scope
	require.Equal(t, before, after, "aggregation identity is unchanged by the rewrite")

	// Idempotent for its own transition; any other writer is refused.
	require.NoError(t, w.store.rewriteCAJournal(t.Context(), id, pin, nil))
	require.ErrorContains(t, w.store.rewriteCAJournal(t.Context(), uuid.NewString(), pin, nil), "another provider transition")
	unchanged, err := w.store.kube.CoreV1().ConfigMaps(w.store.namespace).Get(t.Context(), rotationJournalName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, journal.ResourceVersion, unchanged.ResourceVersion)
}

func TestCAJournalRewriteRequiresItsPin(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*providerCARewrite){
		"other journal":  func(p *providerCARewrite) { p.JournalUID = "other" },
		"stale version":  func(p *providerCARewrite) { p.PriorResourceVersion = "0" },
		"changed digest": func(p *providerCARewrite) { p.PriorSHA256 = certificateJournalSHA256("other") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := completedLifecycleFixture(t)
			pin := caRewritePin(t, w)
			edit(&pin)
			require.Error(t, w.store.rewriteCAJournal(t.Context(), uuid.NewString(), pin, nil))
			_, state := storedCAJournal(t, w.store)
			require.Equal(t, "radius", state.Provider, "a refused rewrite changes nothing")
		})
	}
}

func TestCAJournalProviderHistoryValidation(t *testing.T) {
	t.Parallel()
	w := completedLifecycleFixture(t)
	rewritten, err := w.state.rewriteForExternalProvider(uuid.NewString(), w.store.now())
	require.NoError(t, err)
	_, err = rewritten.rewriteForExternalProvider(uuid.NewString(), w.store.now())
	require.Error(t, err, "a rewritten journal cannot be rewritten again")
	for name, edit := range map[string]func(*certificateLifecycle){
		"bad transition":  func(s *certificateLifecycle) { s.ProviderHistory.TransitionID = "x" },
		"radius provider": func(s *certificateLifecycle) { s.Provider = "radius" },
		"prior external":  func(s *certificateLifecycle) { s.ProviderHistory.PriorProvider = "external" },
		"unfinished":      func(s *certificateLifecycle) { s.Phase = rotationRetire },
		"live consumers": func(s *certificateLifecycle) {
			s.Consumers = []certificateConsumerPin{{WorkloadUID: "w", WorkloadGeneration: 1, PodName: "p", PodUID: "p",
				ServiceAccount: "controller", ServiceAccountUID: "sa", TrustOnly: true}}
		},
		"no prior internal": func(s *certificateLifecycle) { delete(s.ProviderHistory.PriorPlanes, "internal") },
		"aggregation drift": func(s *certificateLifecycle) {
			plane := s.ProviderHistory.PriorPlanes["aggregation"]
			plane.Affected = !plane.Affected
			s.ProviderHistory.PriorPlanes["aggregation"] = plane
		},
	} {
		t.Run(name, func(t *testing.T) {
			state, err := w.state.rewriteForExternalProvider(uuid.NewString(), w.store.now())
			require.NoError(t, err)
			edit(&state)
			require.Error(t, state.validate(w.store.now()))
		})
	}
	// The retired internal plane is history, not trust: it may expire without
	// blocking the journal, but it must keep its structure and identity pins.
	certs, err := parseCertificateBundlePEM(rewritten.ProviderHistory.PriorPlanes["internal"].NewCA)
	require.NoError(t, err)
	expired := certs[0].NotAfter.Add(time.Hour)
	require.NoError(t, rewritten.validateProviderHistory(expired))
	tampered, err := cloneCertificateLifecycle(rewritten)
	require.NoError(t, err)
	internal := tampered.ProviderHistory.PriorPlanes["internal"]
	internal.Source.SHA256 = certificateJournalSHA256("other")
	tampered.ProviderHistory.PriorPlanes["internal"] = internal
	require.Error(t, tampered.validateProviderHistory(expired))

	// Without history, an external journal cannot hide an internal-only rotation.
	unrewritten := rewritten
	unrewritten.ProviderHistory = nil
	if !unrewritten.Planes["aggregation"].Affected {
		require.ErrorContains(t, unrewritten.validate(w.store.now()), "no trust plane")
	}
}
