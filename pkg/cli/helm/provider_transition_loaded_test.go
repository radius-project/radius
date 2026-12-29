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
	"strings"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	"github.com/stretchr/testify/require"
)

// providerObservation reports every component fresh on provider and mode.
func providerObservation(provider authz.TLSProvider, mode authz.Mode, cas ...string) LoadedTrustObservation {
	observation := loadedObservation(cas...)
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for index := range observation.Consumers {
		consumer := &observation.Consumers[index]
		consumer.StartedAt, consumer.Age = started, time.Second
		consumer.Report.Provider, consumer.Report.Mode, consumer.Report.InitializedAt = provider, mode, started.Add(time.Second)
		if provider == authz.TLSProviderExternal {
			consumer.State = LoadedTrustExternal
			consumer.Report.Authorities = []loadedtrust.Authority{{Name: loadedtrust.AuthorityInternalComponent}}
		}
	}
	observation.Complete = provider == authz.TLSProviderRadius
	return observation
}

func TestProviderLoadedTrust(t *testing.T) {
	t.Parallel()
	ca := strings.Repeat("a", 64)
	tests := []struct {
		name     string
		provider authz.TLSProvider
		mode     authz.Mode
		ca       string
		mutate   func(*LoadedTrustObservation)
		want     string
		engine   bool
	}{
		{name: "radius", provider: authz.TLSProviderRadius, mode: authz.ModeEnforce, ca: ca},
		{name: "external", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun},
		{name: "no consumers", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) { o.Consumers = nil }, want: "no loaded-trust consumers"},
		{name: "a scaled-down component is not covered", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) { o.Consumers = o.Consumers[1:] }, want: "ucp has no running pod"},
		{name: "source provider still loaded", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) { o.Consumers[1].Report.Provider = authz.TLSProviderRadius }, want: "reports provider radius"},
		{name: "stale external report", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) { o.Consumers[2].Age = loadedtrust.FreshnessBound + time.Second }, want: "stale"},
		{name: "external report from a previous container", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) {
				o.Consumers[3].Report.InitializedAt = o.Consumers[3].StartedAt.Add(-time.Second)
			},
			want: "predates-container"},
		{name: "mode differs", provider: authz.TLSProviderExternal, mode: authz.ModeEnforce,
			mutate: func(o *LoadedTrustObservation) { o.Consumers[4].Report.Mode = authz.ModeDryRun }, want: "reports mode dryRun"},
		{name: "unobservable pod", provider: authz.TLSProviderRadius, mode: authz.ModeEnforce, ca: ca,
			mutate: func(o *LoadedTrustObservation) {
				o.Consumers[0].State, o.Consumers[0].Report = LoadedTrustUnobservable, nil
			}, want: "unobservable"},
		{name: "ambiguous pod", provider: authz.TLSProviderRadius, mode: authz.ModeEnforce, ca: ca,
			mutate: func(o *LoadedTrustObservation) { o.Consumers[0].State = LoadedTrustAmbiguous }, want: "ambiguous"},
		{name: "radius without the internal CA", provider: authz.TLSProviderRadius, mode: authz.ModeEnforce, ca: strings.Repeat("c", 64),
			want: "has not loaded the current internal CA"},
		{name: "radius with a second anchor", provider: authz.TLSProviderRadius, mode: authz.ModeEnforce, ca: ca,
			mutate: func(o *LoadedTrustObservation) {
				o.Consumers[3].Report.Authorities[0].CASHA256 = append(o.Consumers[3].Report.Authorities[0].CASHA256, strings.Repeat("b", 64))
			},
			want: "trusts a CA other than the current internal CA"},
		{name: "external report carrying Radius trust", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) { o.Consumers[2].Report.Authorities[0].CASHA256 = []string{ca} },
			want:   "reports Radius trust"},
		{name: "external report carrying a Radius trust bundle", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) { o.Consumers[1].Report.Authorities[0].TrustBundleSHA256 = ca },
			want:   "reports Radius trust"},
		{name: "missing engine producer names the tracking issue", provider: authz.TLSProviderExternal, mode: authz.ModeDryRun,
			mutate: func(o *LoadedTrustObservation) { *o = withoutEngineProducer(*o) }, want: "bicep-de-0: missing", engine: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			observation := providerObservation(tt.provider, tt.mode, ca)
			if tt.mutate != nil {
				tt.mutate(&observation)
			}
			err := checkProviderLoadedTrust(tt.provider, tt.mode, tt.ca, observation)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
			require.Equal(t, tt.engine, errors.Is(err, errLoadedTrustEngineProducer))
		})
	}
}
