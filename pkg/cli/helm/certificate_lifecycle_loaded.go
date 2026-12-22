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
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
)

type loadedTrustObserveFunc func(context.Context, LoadedTrustTarget) (LoadedTrustObservation, error)

// observeLoaded is the production loaded-trust barrier, run under the held operation Lease.
func (e *certificateLifecycleExecutor) observeLoaded(ctx context.Context, state certificateLifecycle) error {
	if err := e.writer.check(ctx); err != nil {
		return err
	}
	if err := observeLifecycleLoadedTrust(ctx, loadedTrustObserverFor(e.observeLoadedTrust, e.kubeContext), state, checkLifecycleLoadedTrust); err != nil {
		return err
	}
	return e.writer.check(ctx)
}

// preflightLoaded runs before any Lease or write. It fails closed on any consumer whose
// loaded trust a later barrier could not observe.
func (e *certificateLifecycleExecutor) preflightLoaded(ctx context.Context, state certificateLifecycle) error {
	return observeLifecycleLoadedTrust(ctx, loadedTrustObserverFor(e.observeLoadedTrust, e.kubeContext), state, checkLifecycleLoadedTrustPreflight)
}

// loadedTrustObserverFor returns override, or an observer that only reads: inventory,
// one port-forward tunnel per UCP replica and one aggregated discovery request.
func loadedTrustObserverFor(override loadedTrustObserveFunc, kubeContext string) loadedTrustObserveFunc {
	if override != nil {
		return override
	}
	return func(ctx context.Context, target LoadedTrustTarget) (LoadedTrustObservation, error) {
		config, err := clikubernetes.NewCLIClientConfig(kubeContext)
		if err != nil {
			return LoadedTrustObservation{}, err
		}
		return ObserveLoadedTrust(ctx, config, target)
	}
}

// blockedTrustError lists the blocked consumers after prefix and, when the engine has
// no loaded-trust producer, names that gap.
func blockedTrustError(prefix string, blocked []string, engine bool) error {
	err := errors.New(prefix + strings.Join(blocked, ", "))
	if engine {
		return errors.Join(err, errLoadedTrustEngineProducer)
	}
	return err
}

func observeLifecycleLoadedTrust(ctx context.Context, observe loadedTrustObserveFunc, state certificateLifecycle,
	predicate func(certificateLifecycle, LoadedTrustObservation) error) error {
	// UCP's aggregation leaf is verified against the published source, which holds old and new until retirement.
	aggregation, found := state.Planes["aggregation"]
	if !found || len(aggregation.Source.Bundle) == 0 {
		return errors.New("certificate lifecycle has no published aggregation trust to observe against")
	}
	observation, err := observe(ctx, LoadedTrustTarget{Namespace: state.Namespace, Release: state.Release,
		AggregationCA: bytes.Clone(aggregation.Source.Bundle)})
	if err != nil {
		return fmt.Errorf("cannot observe loaded trust: %w", err)
	}
	return predicate(state, observation)
}

// errLoadedTrustEngineProducer explains why a missing engine report blocks a rotation that
// changes internal trust. A missing report is never treated as success.
var errLoadedTrustEngineProducer = errors.New("the deployment engine (bicep-de) has no loaded-trust producer yet, " +
	"so a rotation that changes internal trust stays blocked until a paired engine release ships one (radius-project/radius#14047)")

// internalTrustExpectation is what every internal consumer must have loaded.
type internalTrustExpectation int

const (
	// expectReported: a fresh report, whichever CA is loaded.
	expectReported internalTrustExpectation = iota
	// expectOverlap: both the previous and the target CA.
	expectOverlap
	// expectTarget: the target CA, while the retired CA may still be loaded.
	expectTarget
	// expectTargetOnly: the target CA and never the retired CA.
	expectTargetOnly
	// expectPreviousOnly: the previous CA and never the abandoned target CA.
	expectPreviousOnly
)

// checkLifecycleLoadedTrust decides whether an observation proves the loaded-trust barrier of
// the recorded phase. Until the internal source is retired every consumer must trust both the
// previous and the target CA. During retirement it must trust the target; only a complete
// lifecycle requires the retired CA to be unloaded everywhere. A reverted lifecycle requires
// every consumer to be back on the previous CA alone.
func checkLifecycleLoadedTrust(state certificateLifecycle, observation LoadedTrustObservation) error {
	internal := state.Planes["internal"]
	expect := expectOverlap
	switch state.Phase {
	case rotationAdopt, rotationIssue, rotationReady:
	case rotationRetire:
		if internal.Affected && bytes.Equal(internal.Source.Bundle, internal.NewCA) {
			expect = expectTarget
		}
	case rotationComplete:
		expect = expectTargetOnly
	case rotationReverted:
		expect = expectPreviousOnly
	default:
		return fmt.Errorf("certificate phase %s has no loaded-trust barrier", state.Phase)
	}
	return checkPlanesLoadedTrust(state, expect, observation)
}

// checkLifecycleLoadedTrustPreflight checks only that every barrier of the lifecycle will be
// observable; it does not require any particular CA to be loaded yet.
func checkLifecycleLoadedTrustPreflight(state certificateLifecycle, observation LoadedTrustObservation) error {
	return checkPlanesLoadedTrust(state, expectReported, observation)
}

func checkPlanesLoadedTrust(state certificateLifecycle, expect internalTrustExpectation, observation LoadedTrustObservation) error {
	internal, aggregation := state.Planes["internal"], state.Planes["aggregation"]
	if !internal.Affected && !aggregation.Affected {
		return errors.New("certificate lifecycle has no affected plane to observe")
	}
	if internal.Affected {
		if err := checkInternalLoadedTrust(internal, expect, observation); err != nil {
			return err
		}
	}
	if aggregation.Affected {
		return checkAggregationEvidence(observation)
	}
	return nil
}

func checkInternalLoadedTrust(plane certificateLifecyclePlane, expect internalTrustExpectation, observation LoadedTrustObservation) error {
	if err := checkInternalReported(observation); err != nil || expect == expectReported {
		return err
	}
	_, previous, err := rotationHistoricalDigest(plane.OldCA)
	if err != nil || len(previous) != 1 {
		return errors.New("internal plane has no previous CA fingerprint")
	}
	_, target, err := rotationHistoricalDigest(plane.NewCA)
	if err != nil || len(target) != 1 {
		return errors.New("internal plane has no target CA fingerprint")
	}
	// Every phase also bounds the loaded set: an unrelated CA is never part of a barrier.
	allowed := []string{previous[0], target[0]}
	switch expect {
	case expectTargetOnly:
		allowed = target
	case expectPreviousOnly:
		allowed = previous
	}
	for _, consumer := range observation.Consumers {
		if err := checkConsumerInternalTrust(consumer, expect, previous[0], target[0]); err != nil {
			return err
		}
		if !authoritiesWithin(consumer, allowed) {
			return fmt.Errorf("%s/%s trusts an internal CA outside this lifecycle", consumer.Component, consumer.PodName)
		}
	}
	return nil
}

func checkConsumerInternalTrust(consumer LoadedTrustConsumer, expect internalTrustExpectation, previous, target string) error {
	if expect == expectPreviousOnly {
		if !AuthoritiesContainCA(previous)(consumer) {
			return fmt.Errorf("%s/%s has not loaded the previous internal CA", consumer.Component, consumer.PodName)
		}
		if !AuthoritiesExcludeCA(target)(consumer) {
			return fmt.Errorf("%s/%s still trusts the abandoned target internal CA", consumer.Component, consumer.PodName)
		}
		return nil
	}
	if !AuthoritiesContainCA(target)(consumer) {
		return fmt.Errorf("%s/%s has not loaded the target internal CA", consumer.Component, consumer.PodName)
	}
	if expect == expectOverlap && !AuthoritiesContainCA(previous)(consumer) {
		return fmt.Errorf("%s/%s has not loaded both the previous and target internal CA", consumer.Component, consumer.PodName)
	}
	if expect == expectTargetOnly && !AuthoritiesExcludeCA(previous)(consumer) {
		return fmt.Errorf("%s/%s still trusts the retired internal CA", consumer.Component, consumer.PodName)
	}
	return nil
}

// authoritiesWithin holds when every CA each reported authority trusts is in allowed.
func authoritiesWithin(consumer LoadedTrustConsumer, allowed []string) bool {
	for _, authority := range consumer.Report.Authorities {
		for _, ca := range authority.CASHA256 {
			if !slices.Contains(allowed, ca) {
				return false
			}
		}
	}
	return true
}

// checkInternalReported fails closed unless every inventoried consumer has a fresh
// Radius report. A missing report is never success.
func checkInternalReported(observation LoadedTrustObservation) error {
	if len(observation.Consumers) == 0 {
		return errors.New("observation found no loaded-trust consumers")
	}
	var blocked []string
	engine := false
	for _, consumer := range observation.Consumers {
		if consumer.State == LoadedTrustReported {
			continue
		}
		engine = engine || consumer.Component == loadedtrust.ComponentEngine && consumer.State == LoadedTrustMissing
		blocked = append(blocked, fmt.Sprintf("%s/%s: %s", consumer.Component, consumer.PodName, consumer.State))
	}
	if len(blocked) > 0 || !observation.Complete {
		return blockedTrustError("internal trust is unproven for ", blocked, engine)
	}
	return nil
}

// checkAggregationEvidence accepts only post-switch, unattributed evidence that the
// Kubernetes API server completed a handshake with the same leaf the observer verified
// against the phase's anchors. It cannot show any API server's trust before the switch.
func checkAggregationEvidence(observation LoadedTrustObservation) error {
	if len(observation.Replicas) == 0 {
		return errors.New("observation reached no UCP replica")
	}
	for _, replica := range observation.Replicas {
		if replica.ServingLeafSHA256 == "" {
			return fmt.Errorf("UCP replica %s presented no verified aggregation leaf", replica.PodUID)
		}
		evidence := replica.Aggregation
		if evidence != nil && evidence.Attribution == loadedtrust.AttributionUnattributed &&
			evidence.ServingLeafSHA256 == replica.ServingLeafSHA256 {
			return nil
		}
	}
	return errors.New("the Kubernetes API server has not completed an aggregation handshake with a verified UCP leaf")
}
