/*
Copyright 2023 The Radius Authors.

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
	"errors"
	"fmt"
	"slices"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/loadedtrust"
)

// checkProviderLoadedTrust holds only when every Radius component runs a process that
// loaded provider and mode. A component with no running pod, a missing, stale or
// ambiguous report, or a report from an earlier container never counts. The observer
// classifies external reports before its freshness checks, so they are re-checked here.
// With the radius provider every consumer must trust exactly internalCA; with the
// external provider no consumer may report any Radius trust anchor.
func checkProviderLoadedTrust(provider authz.TLSProvider, mode authz.Mode, internalCA string, observation LoadedTrustObservation) error {
	if len(observation.Consumers) == 0 {
		return errors.New("observation found no loaded-trust consumers")
	}
	if provider == authz.TLSProviderRadius && internalCA == "" {
		return errors.New("the radius provider barrier requires the current internal CA")
	}
	var blocked []string
	engine := false
	for _, workload := range loadedTrustWorkloads {
		if !slices.ContainsFunc(observation.Consumers, func(consumer LoadedTrustConsumer) bool {
			return consumer.Component == workload.component
		}) {
			blocked = append(blocked, workload.component+" has no running pod")
			engine = engine || workload.component == loadedtrust.ComponentEngine
		}
	}
	for _, consumer := range observation.Consumers {
		if reason := providerConsumerBlocked(provider, mode, internalCA, consumer); reason != "" {
			engine = engine || consumer.Component == loadedtrust.ComponentEngine && consumer.State == LoadedTrustMissing
			blocked = append(blocked, fmt.Sprintf("%s/%s: %s", consumer.Component, consumer.PodName, reason))
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return blockedTrustError(fmt.Sprintf("components have not loaded TLS provider %s in mode %s: ", provider, mode), blocked, engine)
}

func providerConsumerBlocked(provider authz.TLSProvider, mode authz.Mode, internalCA string, consumer LoadedTrustConsumer) string {
	want := LoadedTrustReported
	if provider == authz.TLSProviderExternal {
		want = LoadedTrustExternal
	}
	report := consumer.Report
	switch {
	case consumer.State != want && consumer.State != LoadedTrustReported && consumer.State != LoadedTrustExternal:
		return consumer.State
	case report == nil:
		return LoadedTrustMissing
	case report.Provider != provider:
		return "reports provider " + string(report.Provider)
	case consumer.State != want:
		return consumer.State
	case report.Mode != mode:
		return "reports mode " + string(report.Mode)
	case consumer.Age < 0 || consumer.Age > loadedtrust.FreshnessBound:
		return LoadedTrustStale
	case consumer.StartedAt.IsZero() || report.InitializedAt.Before(consumer.StartedAt):
		return LoadedTrustPredatesContainer
	case provider == authz.TLSProviderRadius && !AuthoritiesContainCA(internalCA)(consumer):
		return "has not loaded the current internal CA"
	case provider == authz.TLSProviderRadius && slices.ContainsFunc(report.Authorities, func(authority loadedtrust.Authority) bool {
		return !slices.Equal(authority.CASHA256, []string{internalCA})
	}):
		// A steady radius provider trusts one internal CA; any other anchor is unwanted.
		return "trusts a CA other than the current internal CA"
	case provider == authz.TLSProviderExternal && slices.ContainsFunc(report.Authorities, func(authority loadedtrust.Authority) bool {
		return len(authority.CASHA256) != 0 || authority.TrustBundleSHA256 != "" || len(authority.Receivers) != 0
	}):
		// An external consumer that reports no Radius anchors cannot have loaded a
		// staged or leftover internal CA, which is what lets external->radius stage one.
		return "reports Radius trust"
	}
	return ""
}
