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
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	"github.com/stretchr/testify/require"
)

func caFingerprint(t *testing.T, bundle []byte) string {
	t.Helper()
	_, hashes, err := rotationHistoricalDigest(bundle)
	require.NoError(t, err)
	require.Len(t, hashes, 1)
	return hashes[0]
}

// loadedObservation reports every Radius component as trusting exactly cas.
func loadedObservation(cas ...string) LoadedTrustObservation {
	cas = slices.Sorted(slices.Values(cas))
	observation := LoadedTrustObservation{Complete: true,
		Replicas: []LoadedTrustReplica{{PodUID: "ucp-0", ServingLeafSHA256: "leaf-0",
			Aggregation: &loadedtrust.AggregationEvidence{Challenge: "c", ReceivedAt: time.Now(),
				ServingLeafSHA256: "leaf-0", Attribution: loadedtrust.AttributionUnattributed}}}}
	for _, component := range []string{loadedtrust.ComponentUCP, loadedtrust.ComponentApplicationsRP,
		loadedtrust.ComponentDynamicRP, loadedtrust.ComponentController, loadedtrust.ComponentEngine} {
		observation.Consumers = append(observation.Consumers, LoadedTrustConsumer{Component: component,
			PodName: component + "-0", State: LoadedTrustReported,
			Report: &loadedtrust.Report{Authorities: []loadedtrust.Authority{{Name: "internal-component", CASHA256: cas}}}})
	}
	return observation
}

func withoutEngineProducer(observation LoadedTrustObservation) LoadedTrustObservation {
	observation.Complete = false
	for index := range observation.Consumers {
		if observation.Consumers[index].Component == loadedtrust.ComponentEngine {
			observation.Consumers[index].State, observation.Consumers[index].Report = LoadedTrustMissing, nil
		}
	}
	return observation
}

func TestLifecycleLoadedTrustInternalPlane(t *testing.T) {
	t.Parallel()
	state, _ := lifecycleFixture(t)
	internal := state.Planes["internal"]
	old, next := caFingerprint(t, internal.OldCA), caFingerprint(t, internal.NewCA)

	// Retirement evidence is taken before the new-only source is published, so retire
	// with an overlapping source is still an overlap barrier.
	for _, phase := range []rotationPhase{rotationAdopt, rotationIssue, rotationReady, rotationRetire} {
		state.Phase = phase
		require.NoError(t, checkLifecycleLoadedTrust(state, loadedObservation(old, next)), phase)
		require.ErrorContains(t, checkLifecycleLoadedTrust(state, loadedObservation(next)), "previous and target", phase)
		require.ErrorContains(t, checkLifecycleLoadedTrust(state, loadedObservation(old)), "target internal CA", phase)
	}

	// Once the internal source is retired, consumers may still hold the old CA until they reload.
	internal.Source.Bundle = internal.NewCA
	state.Planes["internal"] = internal
	state.Phase = rotationRetire
	require.NoError(t, checkLifecycleLoadedTrust(state, loadedObservation(old, next)))
	require.NoError(t, checkLifecycleLoadedTrust(state, loadedObservation(next)))
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, loadedObservation(old)), "target internal CA")

	state.Phase = rotationComplete
	require.NoError(t, checkLifecycleLoadedTrust(state, loadedObservation(next)))
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, loadedObservation(old, next)), "retired internal CA")
	for _, phase := range []rotationPhase{certificatePrepare, rotationPublish, rotationRecovering} {
		state.Phase = phase
		require.ErrorContains(t, checkLifecycleLoadedTrust(state, loadedObservation(old, next)), "no loaded-trust barrier", phase)
	}

	// Reverting is proven only when every consumer is back on the previous CA alone.
	internal.Source.Bundle = internal.OldCA
	state.Planes["internal"] = internal
	state.Phase = rotationReverted
	require.NoError(t, checkLifecycleLoadedTrust(state, loadedObservation(old)))
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, loadedObservation(old, next)), "abandoned target internal CA")
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, loadedObservation(next)), "has not loaded the previous internal CA")
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, withoutEngineProducer(loadedObservation(old))), "radius-project/radius#14047")

	// A well-formed report that also trusts an unrelated CA never proves a barrier.
	unrelated := strings.Repeat("f", 64)
	for phase, cas := range map[rotationPhase][]string{rotationReverted: {old}, rotationComplete: {next}, rotationAdopt: {old, next}} {
		state.Phase = phase
		observation := loadedObservation(cas...)
		observation.Consumers[1].Report.Authorities[0].CASHA256 = slices.Sorted(slices.Values(append(cas, unrelated)))
		require.ErrorContains(t, checkLifecycleLoadedTrust(state, observation), "applications-rp-0 trusts an internal CA outside this lifecycle", phase)
	}
}

func TestLifecycleLoadedTrustFailsClosed(t *testing.T) {
	t.Parallel()
	state, _ := lifecycleFixture(t)
	state.Phase = rotationAdopt
	old, next := caFingerprint(t, state.Planes["internal"].OldCA), caFingerprint(t, state.Planes["internal"].NewCA)

	err := checkLifecycleLoadedTrust(state, withoutEngineProducer(loadedObservation(old, next)))
	require.ErrorContains(t, err, "bicep-de")
	require.ErrorContains(t, err, "radius-project/radius#14047")

	stale := loadedObservation(old, next)
	stale.Complete = false
	stale.Consumers[1].State = LoadedTrustStale
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, stale), "applications-rp/applications-rp-0: stale")

	// A complete flag never substitutes for each consumer's own state.
	lying := loadedObservation(old, next)
	lying.Consumers[2].State = LoadedTrustExternal
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, lying), "dynamic-rp-0: external")

	require.ErrorContains(t, checkLifecycleLoadedTrust(state, LoadedTrustObservation{Complete: true}), "no loaded-trust consumers")
}

func TestLifecycleLoadedTrustAggregationOnly(t *testing.T) {
	t.Parallel()
	state, _ := lifecycleFixture(t)
	internal := state.Planes["internal"]
	internal.Affected, internal.NewCA = false, internal.OldCA
	internal.Source.Bundle = internal.OldCA
	state.Planes["internal"] = internal
	state.Phase = rotationIssue
	unchanged := caFingerprint(t, internal.OldCA)

	// Internal trust is unchanged, so a missing engine report does not block aggregation-only rotation.
	require.NoError(t, checkLifecycleLoadedTrust(state, withoutEngineProducer(loadedObservation(unchanged))))

	external := loadedObservation()
	external.Complete = false
	for index := range external.Consumers {
		external.Consumers[index].State = LoadedTrustExternal
	}
	delete(state.Planes, "internal")
	state.Provider = "external"
	require.NoError(t, checkLifecycleLoadedTrust(state, external))

	unproven := external
	unproven.Replicas = []LoadedTrustReplica{{PodUID: "ucp-0", ServingLeafSHA256: "leaf-0"}}
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, unproven), "aggregation")

	foreign := external
	foreign.Replicas = []LoadedTrustReplica{{PodUID: "ucp-0", ServingLeafSHA256: "leaf-0",
		Aggregation: &loadedtrust.AggregationEvidence{ServingLeafSHA256: "other", Attribution: loadedtrust.AttributionUnattributed}}}
	require.ErrorContains(t, checkLifecycleLoadedTrust(state, foreign), "aggregation")

	require.ErrorContains(t, checkLifecycleLoadedTrust(state, LoadedTrustObservation{}), "no UCP replica")
}

func TestLifecycleLoadedTrustPreflight(t *testing.T) {
	t.Parallel()
	state, _ := lifecycleFixture(t)
	state.Phase = certificatePrepare
	old := caFingerprint(t, state.Planes["internal"].OldCA)

	// Before adoption only observability matters, not which CA is loaded.
	require.NoError(t, checkLifecycleLoadedTrustPreflight(state, loadedObservation(old)))
	err := checkLifecycleLoadedTrustPreflight(state, withoutEngineProducer(loadedObservation(old)))
	require.ErrorContains(t, err, "radius-project/radius#14047")

	unaggregated := loadedObservation(old)
	unaggregated.Replicas[0].Aggregation = nil
	require.ErrorContains(t, checkLifecycleLoadedTrustPreflight(state, unaggregated), "aggregation handshake")
}

func TestObserveLifecycleLoadedTrust(t *testing.T) {
	t.Parallel()
	state, _ := lifecycleFixture(t)
	state.Phase = rotationAdopt
	old, next := caFingerprint(t, state.Planes["internal"].OldCA), caFingerprint(t, state.Planes["internal"].NewCA)
	var seen LoadedTrustTarget
	observe := func(_ context.Context, target LoadedTrustTarget) (LoadedTrustObservation, error) {
		seen = target
		return loadedObservation(old, next), nil
	}
	require.NoError(t, observeLifecycleLoadedTrust(t.Context(), observe, state, checkLifecycleLoadedTrust))
	require.Equal(t, LoadedTrustTarget{Namespace: state.Namespace, Release: state.Release,
		AggregationCA: state.Planes["aggregation"].Source.Bundle}, seen)

	failed := errors.New("port-forward refused")
	err := observeLifecycleLoadedTrust(t.Context(), func(context.Context, LoadedTrustTarget) (LoadedTrustObservation, error) {
		return LoadedTrustObservation{}, failed
	}, state, checkLifecycleLoadedTrust)
	require.ErrorIs(t, err, failed)

	delete(state.Planes, "aggregation")
	require.ErrorContains(t, observeLifecycleLoadedTrust(t.Context(), observe, state, checkLifecycleLoadedTrust), "no published aggregation trust")
}
