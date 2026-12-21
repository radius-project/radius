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
	"strings"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/engine"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestRequireInternalAuthChart(t *testing.T) {
	selected := certificateTestChart(t)
	probe := &chart.Chart{Metadata: selected.Metadata}
	for _, file := range selected.Templates {
		if strings.HasSuffix(file.Name, ".tpl") {
			probe.Templates = append(probe.Templates, file)
		}
	}
	probe.Templates = append(probe.Templates, &common.File{Name: "templates/precondition", Data: []byte(`{{ include "radius.authz.requireInternalAuth" . }}`)})
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			values := resolveEffectiveChartValues(selected.Values, nil, modeValues(mode))
			_, err := engine.Render(probe, common.Values{"Values": values})
			if want := authz.RequireInternalAuth(mode); want != nil {
				require.ErrorContains(t, err, want.Error())
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDEAuthenticationModePreflight(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, provider := range []string{"radius", "external"} {
			t.Run(string(mode)+"/"+provider, func(t *testing.T) {
				selected := certificateTestChart(t)
				current := modeValues(mode)
				require.NoError(t, unstructured.SetNestedField(selected.Values, provider, "global", "rbac", "tls", "provider"))
				impl := &Impl{}
				for _, upgrade := range []bool{false, true} {
					options := NewDefaultClusterOptions()
					options.RadiusInstalled = upgrade
					_, target, err := impl.prepareTLSProvider(options, selected, current, nil)
					require.NoError(t, err)
					require.Equal(t, mode, target.mode)
				}

				// Reuse a legacy saved opt-out without silently preserving anonymous DE calls.
				options := NewDefaultClusterOptions()
				options.RadiusInstalled = true
				options.RadiusReleaseValues = copyValues(current)
				setCertificateValues(options.RadiusReleaseValues, map[string]any{"mode": "selfSigned"})
				require.NoError(t, unstructured.SetNestedField(options.RadiusReleaseValues, false, "de", "internalAuth", "enabled"))
				_, _, err := impl.prepareTLSProvider(options, selected, current, nil)
				if mode == authz.ModeOff {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "de.internalAuth.enabled=false")
					require.ErrorContains(t, err, "rad upgrade kubernetes --set de.internalAuth.enabled=null")
				}
				options.Radius.SetArgs = []string{"de.internalAuth.enabled=null"}
				overrides, err := parseUserValuesFromCLI(&options.Radius)
				require.NoError(t, err)
				merged, target, err := impl.prepareTLSProvider(options, selected, overrides, nil)
				require.NoError(t, err)
				require.Equal(t, mode, target.mode)
				_, found, err := unstructured.NestedBool(merged, "de", "internalAuth", "enabled")
				require.NoError(t, err)
				require.False(t, found)
				_, err = impl.prepareCertificateSelection(t.Context(), options, selected, overrides, "", nil)
				require.NoError(t, err, "recovery must preserve stored certificate settings without --reset-values")
			})
		}
	}
}

func TestTLSProviderFlags(t *testing.T) {
	for _, tt := range []struct {
		args []string
		fail bool
	}{
		{nil, false}, {[]string{"--tls-provider=radius"}, false}, {[]string{"--tls-provider=external"}, false},
		{[]string{"--tls-provider="}, true}, {[]string{"--tls-provider=managed"}, true},
		{[]string{"--mtls-provider=external"}, true}, {[]string{"--mtls-provider="}, true},
		{[]string{"--mtls-provider=radius", "--tls-provider=radius"}, true},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var options TLSProviderOptions
			flags := pflag.NewFlagSet("provider", pflag.ContinueOnError)
			options.AddFlags(flags)
			require.NoError(t, flags.Parse(tt.args))
			err := options.ValidateFlags(flags)
			if tt.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func providerTestValues(provider string) map[string]any {
	return map[string]any{"global": map[string]any{"rbac": map[string]any{
		"enabled": true, "tls": map[string]any{"provider": provider},
	}}}
}

func TestTLSProviderSelection(t *testing.T) {
	defaults := certificateTestChart(t)
	require.NoError(t, unstructured.SetNestedField(defaults.Values, true, "global", "rbac", "enabled"))
	for _, tt := range []struct {
		name    string
		options ClusterOptions
		current map[string]any
		fail    string
	}{
		{name: "fresh external", options: ClusterOptions{TLS: TLSProviderOptions{Provider: "external"}}, current: map[string]any{}},
		{name: "preserve external", options: ClusterOptions{RadiusReleaseValues: providerTestValues("external")}, current: map[string]any{}},
		{name: "explicit same provider", options: ClusterOptions{RadiusReleaseValues: providerTestValues("external"), TLS: TLSProviderOptions{Provider: "external"}}, current: map[string]any{}},
		{name: "switch radius external", options: ClusterOptions{RadiusReleaseValues: providerTestValues("radius"), TLS: TLSProviderOptions{Provider: "external"}}, current: map[string]any{}, fail: "--confirm-tls-provider-outage"},
		{name: "switch radius external with consent", options: ClusterOptions{RadiusReleaseValues: providerTestValues("radius"), TLS: TLSProviderOptions{Provider: "external", ConfirmOutage: true}}, current: map[string]any{}},
		{name: "switch external radius", options: ClusterOptions{RadiusReleaseValues: providerTestValues("external")}, current: providerTestValues("radius"), fail: "--confirm-tls-provider-outage"},
		{name: "switch external radius caSecret", options: ClusterOptions{RadiusReleaseValues: providerTestValues("external"), TLS: TLSProviderOptions{ConfirmOutage: true}},
			current: map[string]any{"global": map[string]any{"rbac": map[string]any{"tls": map[string]any{"provider": "radius"}, "certificates": map[string]any{"mode": "caSecret"}}}}, fail: "supports only the selfSigned"},
		{name: "dual selector", options: ClusterOptions{TLS: TLSProviderOptions{Provider: "external"}}, current: providerTestValues("external"), fail: "cannot be combined"},
		{name: "reset stored", options: ClusterOptions{RadiusReleaseValues: providerTestValues("external"), ResetValues: true}, current: map[string]any{}, fail: "cannot discard"},
		{name: "scalar off cannot discard external", options: ClusterOptions{RadiusReleaseValues: providerTestValues("external")},
			current: map[string]any{"global": map[string]any{"rbac": false}}, fail: "Off is not a transition bridge"},
		{name: "legacy value", current: map[string]any{"global": map[string]any{"rbac": map[string]any{"mtls": map[string]any{"provider": "external"}}}}, fail: "must not default"},
		{name: "legacy stored", options: ClusterOptions{RadiusReleaseValues: map[string]any{"global": map[string]any{"rbac": map[string]any{"mtls": map[string]any{"provider": "external"}}}}}, current: map[string]any{}, fail: "must not default"},
		{name: "typo", current: map[string]any{"global": map[string]any{"rbac": map[string]any{"tlsProvider": "external"}}}, fail: "not global.rbac.tlsProvider"},
		{name: "malformed mapping", current: map[string]any{"global": "invalid"}, fail: "invalid"},
		{name: "off", options: ClusterOptions{TLS: TLSProviderOptions{Provider: "radius"}}, current: map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": false}}}, fail: "requires active"},
		{name: "old engine gate", current: map[string]any{"de": map[string]any{"externalIdentity": map[string]any{"enabled": true}}}, fail: "internalAuth"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := copyValues(tt.options.RadiusReleaseValues)
			var logs []string
			impl := &Impl{logger: func(message string, _ ...any) { logs = append(logs, message) }}
			tt.options.RadiusReleaseChart = defaults
			err := testProviderSelection(impl, tt.options, defaults, tt.current, tt.options.RadiusReleaseValues != nil)
			if tt.options.RadiusReleaseValues != nil {
				require.Equal(t, before, tt.options.RadiusReleaseValues)
			}
			if tt.fail != "" {
				require.ErrorContains(t, err, tt.fail)
				return
			}
			require.NoError(t, err)
			require.Contains(t, strings.Join(logs, " "), "EVERY connection")
			if tt.options.TLS.Provider != "" {
				provider, found, err := providerValue(tt.current)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, tt.options.TLS.Provider, provider)
			}
		})
	}
}

func TestTLSProviderSelectedChartAndRotationReject(t *testing.T) {
	chart := certificateTestChart(t)
	delete(chart.Metadata.Annotations, "radius.io/provider-transition-protocol")
	options := ClusterOptions{TLS: TLSProviderOptions{Provider: "external"}}
	current := map[string]any{}
	require.NoError(t, unstructured.SetNestedField(current, true, "global", "rbac", "enabled"))
	err := testProviderSelection(&Impl{}, options, chart, current, false)
	require.ErrorContains(t, err, "selected chart")
	// A selection-only v2 chart keeps ordinary maintenance but cannot execute a transition.
	chart.Metadata.Annotations["radius.io/provider-transition-protocol"] = "2"
	require.NoError(t, testProviderSelection(&Impl{}, options, chart, current, false))
	transition := ClusterOptions{RadiusReleaseValues: providerTestValues("radius"), RadiusReleaseChart: chart,
		TLS: TLSProviderOptions{Provider: "external", ConfirmOutage: true}}
	require.ErrorContains(t, testProviderSelection(&Impl{}, transition, chart, map[string]any{}, true), "protocol v3")
	options.Certificates.RotateCA = true
	_, _, err = (&Impl{}).prepareCertificateTarget(t.Context(), options, chart, current, "")
	require.ErrorContains(t, err, "cannot be combined")
}

func TestTLSProviderDeferredValues(t *testing.T) {
	for _, key := range []string{"providerGeneration", "providerReplicas"} {
		for _, stored := range []bool{false, true} {
			values := providerTestValues("external")
			require.NoError(t, unstructured.SetNestedField(values, nil, "global", "rbac", key))
			before := copyValues(values)
			options, current := ClusterOptions{}, values
			if stored {
				options.RadiusReleaseValues, current = values, map[string]any{}
				options.RadiusReleaseChart = certificateTestChart(t)
			}
			err := testProviderSelection(&Impl{}, options, certificateTestChart(t), current, stored)
			require.ErrorIs(t, err, errLegacyProviderValues)
			require.Equal(t, before, values)
		}
	}
}

func TestProviderHistoryMaintenance(t *testing.T) {
	for _, tt := range []struct {
		name, old, next, stored, current, fail string
		reset, confirm                         bool
		blocked                                error
	}{
		{name: "external default unchanged", old: "external", next: "external"},
		{name: "external default to radius", old: "external", next: "radius", confirm: true},
		{name: "radius default to external", old: "radius", next: "external", blocked: errProviderOutageConsent},
		{name: "radius default to external with consent", old: "radius", next: "external", confirm: true},
		{name: "stored provider wins on both charts", old: "radius", next: "radius", stored: "external"},
		{name: "current provider matches deployed default", old: "external", next: "radius", current: "external"},
		{name: "reset compares installed default", old: "external", next: "radius", reset: true, confirm: true, fail: "Off is not a transition bridge"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			installed := providerHistoryRevision(t, 1, "0.45.0", releasecommon.StatusDeployed, tt.old)
			if tt.stored != "" {
				installed.Config = providerTestValues(tt.stored)
			}
			selected := providerHistoryRevision(t, 2, "0.46.0", releasecommon.StatusPendingUpgrade, tt.next).Chart
			current := map[string]any{}
			if tt.current != "" {
				current = providerTestValues(tt.current)
			}
			options := NewDefaultClusterOptions()
			options.RadiusReleaseChart = installed.Chart
			options.RadiusReleaseValues = installed.Config
			options.ResetValues = tt.reset
			options.TLS.ConfirmOutage = tt.confirm
			before := copyValues(installed.Config)
			err := testProviderSelection(&Impl{}, options, selected, current, true)
			require.Equal(t, before, installed.Config)
			switch {
			case tt.blocked != nil:
				require.ErrorIs(t, err, tt.blocked)
			case tt.fail != "":
				require.ErrorContains(t, err, tt.fail)
			default:
				require.NoError(t, err)
			}
		})
	}
}

func testProviderSelection(i *Impl, options ClusterOptions, selected *chart.Chart, current map[string]any, installed bool) error {
	var baseline *chartAuthSettings
	if installed {
		settings, err := historicalProviderSettings(&releasev1.Release{Chart: options.RadiusReleaseChart, Config: options.RadiusReleaseValues})
		if err != nil {
			return err
		}

		baseline = &settings
	}
	_, _, err := i.prepareTLSProvider(options, selected, current, baseline)
	return err
}

func TestResetIgnoredLegacyProvider(t *testing.T) {
	selected := certificateTestChart(t)
	deployed := certificateTestChart(t)
	unstructured.RemoveNestedField(deployed.Values, "global", "rbac", "tls", "provider")
	options := ClusterOptions{RadiusInstalled: true, RadiusReleaseChart: deployed, RadiusReleaseValues: providerTestValues("external"), ResetValues: true}
	require.NoError(t, testProviderSelection(&Impl{}, options, selected, providerTestValues("radius"), true))
	options.RadiusReleaseChart = selected
	require.ErrorIs(t, testProviderSelection(&Impl{}, options, selected, providerTestValues("radius"), true), errResetDiscardsStoredProvider)
	require.ErrorIs(t, testProviderSelection(&Impl{}, options, selected, map[string]any{}, true), errResetDiscardsStoredProvider)
}

func TestResetRestatingStoredProvider(t *testing.T) {
	selected := certificateTestChart(t)
	for _, provider := range []string{"radius", "external"} {
		t.Run(provider, func(t *testing.T) {
			options := ClusterOptions{RadiusInstalled: true, RadiusReleaseChart: selected, RadiusReleaseValues: providerTestValues(provider), ResetValues: true}
			require.NoError(t, testProviderSelection(&Impl{}, options, selected, providerTestValues(provider), true), "--set restating the stored provider")

			options.TLS.Provider = provider
			enabled := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}
			require.NoError(t, testProviderSelection(&Impl{}, options, selected, enabled, true), "--tls-provider restating the stored provider")
		})
	}
}
