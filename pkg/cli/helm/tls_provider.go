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
	"errors"
	"fmt"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/spf13/pflag"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var errResetDiscardsStoredProvider = errors.New("--reset-values cannot discard stored TLS provider settings; restate the stored provider with --tls-provider or --set global.rbac.tls.provider to reset other values")

var errLegacyProviderValues = errors.New("provider protocol v1 values are unsupported; rad records TLS provider transitions in its journal, not in Helm values")

const (
	// providerTransitionExecutionProtocol marks charts that render the steps of a provider transition journal.
	providerTransitionExecutionProtocol = "3"

	confirmProviderOutageFlag     = "confirm-tls-provider-outage"
	recoverProviderTransitionFlag = "recover-tls-provider-transition"
)

// TLSProviderOptions selects transport independently of caller authentication and certificate mode.
type TLSProviderOptions struct {
	Provider string
	// ConfirmOutage consents to stopping every Radius workload during a provider
	// transition. --yes never implies it.
	ConfirmOutage bool
	// Recover restores an unfinished transition that has not reached applying.
	Recover bool
	legacy  string
	// transition is the provider selection an upgrade must run as a transition.
	transition *providerTransitionRequest
}

// AddFlags registers the selector and an explicit diagnostic for the former flag.
func (o *TLSProviderOptions) AddFlags(flags *pflag.FlagSet) {
	flags.StringVar(&o.Provider, "tls-provider", "", "Internal encryption provider: radius (default) or external (operator protects every connection, including storage and queues)")
	flags.StringVar(&o.legacy, "mtls-provider", "", "Unsupported legacy provider selector; use --tls-provider on a token-authenticated installation")
}

// AddTransitionFlags registers the provider transition flags of rad upgrade kubernetes.
func (o *TLSProviderOptions) AddTransitionFlags(flags *pflag.FlagSet) {
	flags.BoolVar(&o.ConfirmOutage, confirmProviderOutageFlag, false, "Consent to stopping all Radius workloads while the TLS provider changes; Radius is unavailable until the transition completes (--yes does not imply this)")
	flags.BoolVar(&o.Recover, recoverProviderTransitionFlag, false, "Restore the source TLS provider for a transition interrupted before its point of no return")
}

// ValidateFlags never aliases legacy certificate-client identity to token identity.
func (o TLSProviderOptions) ValidateFlags(flags *pflag.FlagSet) error {
	if o.legacy != "" || flags != nil && flags.Changed("mtls-provider") {
		return errors.New("--mtls-provider is unsupported; use --tls-provider for token-authenticated installations; legacy installations and journals require a separately supported migration")
	}
	if flags != nil && flags.Changed("tls-provider") && o.Provider == "" {
		return errors.New("--tls-provider must not be empty")
	}
	if o.Recover && (o.Provider != "" || o.ConfirmOutage) {
		return fmt.Errorf("--%s cannot be combined with --tls-provider or --%s", recoverProviderTransitionFlag, confirmProviderOutageFlag)
	}
	return (authz.Options{TLSProvider: authz.TLSProvider(o.Provider)}).ValidateTLSProvider()
}

func providerValue(values map[string]any) (string, bool, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(values, "global", "rbac")
	if err != nil {
		return "", false, fmt.Errorf("invalid global.rbac mapping: %w", err)
	}
	if found {
		// Helm historically accepts these values to turn RBAC off. A stored
		// external selection is still protected by the installed-provider guard.
		disabled := raw == nil || raw == false || raw == "" || raw == int64(0) || raw == float64(0) || raw == int(0)
		if disabled {
			return string(authz.TLSProviderRadius), false, nil
		}
		if _, ok := raw.(map[string]any); !ok {
			return "", false, errors.New("invalid global.rbac mapping")
		}
	}
	if _, found, err := unstructured.NestedFieldNoCopy(values, "global", "rbac", "mtls", "provider"); err != nil || found {
		return "", false, errors.New("global.rbac.mtls.provider is unsupported; select global.rbac.tls.provider only after a supported legacy installation migration; existing external settings must not default to radius")
	}
	if _, found, err := unstructured.NestedFieldNoCopy(values, "global", "rbac", "tlsProvider"); err != nil || found {
		return "", false, errors.New("use Helm global.rbac.tls.provider, not global.rbac.tlsProvider")
	}
	for _, name := range []string{"providerGeneration", "providerReplicas"} {
		if _, found, err := unstructured.NestedFieldNoCopy(values, "global", "rbac", name); err != nil || found {
			return "", false, fmt.Errorf("global.rbac.%s: preserve saved values for investigation: %w", name, errLegacyProviderValues)
		}
	}
	value, found, err := unstructured.NestedString(values, "global", "rbac", "tls", "provider")
	if err != nil {
		return "", false, fmt.Errorf("invalid global.rbac.tls.provider: %w", err)
	}
	if !found {
		return string(authz.TLSProviderRadius), false, nil
	}
	if value != "radius" && value != "external" {
		return "", true, errors.New("global.rbac.tls.provider must be radius or external")
	}
	return value, true, nil
}

// A deployed chart without the provider key ignored a stored override, as A6
// did, so resetting values discards no provider setting that was in effect.
func storedProviderHonored(deployed *chart.Chart) bool {
	if deployed == nil {
		return true
	}
	_, found, err := providerValue(deployed.Values)
	return found || err != nil
}

func (i *Impl) prepareTLSProvider(options ClusterOptions, selected *chart.Chart, current map[string]any, baseline *chartAuthSettings) (map[string]any, chartAuthSettings, error) {
	if err := options.TLS.ValidateFlags(nil); err != nil {
		return nil, chartAuthSettings{}, err
	}
	storedProvider, stored, err := providerValue(options.RadiusReleaseValues)
	if err != nil {
		return nil, chartAuthSettings{}, err
	}
	explicitProvider, explicit, err := providerValue(current)
	if err != nil {
		return nil, chartAuthSettings{}, err
	}
	if selected == nil {
		return nil, chartAuthSettings{}, errors.New("missing target Radius chart")
	}
	if _, _, err := providerValue(selected.Values); err != nil {
		return nil, chartAuthSettings{}, err
	}
	if options.TLS.Provider != "" && explicit {
		return nil, chartAuthSettings{}, errors.New("--tls-provider cannot be combined with global.rbac.tls.provider overrides")
	}
	// Resetting values discards nothing when the same command restates the stored provider.
	restated := explicit && explicitProvider == storedProvider || options.TLS.Provider != "" && options.TLS.Provider == storedProvider
	if options.ResetValues && stored && !restated && storedProviderHonored(options.RadiusReleaseChart) {
		return nil, chartAuthSettings{}, errResetDiscardsStoredProvider
	}
	overrides := current
	if options.TLS.Provider != "" {
		overrides = copyValues(current)
		if err := unstructured.SetNestedField(overrides, options.TLS.Provider, "global", "rbac", "tls", "provider"); err != nil {
			return nil, chartAuthSettings{}, err
		}
	}
	saved := options.RadiusReleaseValues
	if options.ResetValues {
		saved = nil
	}
	merged := resolveEffectiveChartValues(selected.Values, saved, overrides)
	target, err := radiusActionSettings(selected, overrides, saved, options.Radius.ChartOptions, options.RadiusInstalled || options.RadiusReleaseValues != nil)
	if err != nil {
		return nil, chartAuthSettings{}, err
	}
	if baseline != nil && baseline.provider != target.provider {
		if err := checkProviderTransitionRequest(providerTransitionRequest{Source: baseline.provider, Target: target.provider,
			Mode: target.mode, ConfirmOutage: options.TLS.ConfirmOutage, CertificateMode: certificateMode(merged)}); err != nil {
			return nil, chartAuthSettings{}, err
		}
		if baseline.mode != target.mode {
			return nil, chartAuthSettings{}, errors.New("a TLS provider transition cannot also change the authorization mode; change them in separate upgrades")
		}
		// Protocol v2 charts select a provider but refuse every transition journal, so they would fail after the drain.
		if providerTransitionProtocol(selected) != providerTransitionExecutionProtocol {
			return nil, chartAuthSettings{}, fmt.Errorf("selected chart cannot execute a TLS provider transition; use a chart that supports provider transition protocol v%s", providerTransitionExecutionProtocol)
		}
	}
	if protocol := providerTransitionProtocol(selected); (explicit || stored && !options.ResetValues || options.TLS.Provider != "") && protocol != "2" && protocol != providerTransitionExecutionProtocol {
		return nil, chartAuthSettings{}, errors.New("selected chart does not support TLS provider protocol v2")
	}
	if target.mode == authz.ModeOff && (options.TLS.Provider != "" || explicit && target.provider == authz.TLSProviderExternal) {
		return nil, chartAuthSettings{}, errors.New("--tls-provider requires active authorization; Off is not a transition bridge")
	}
	// Retain the strict retired-engine flag diagnostics even for chart helpers that accept falsy scalars.
	for _, name := range []string{"ucpMTLS", "externalIdentity"} {
		enabled, _, err := unstructured.NestedBool(merged, "de", name, "enabled")
		if err != nil || enabled {
			return nil, chartAuthSettings{}, fmt.Errorf("de.%s.enabled is unsupported; a paired token-capable engine uses de.internalAuth.enabled", name)
		}
	}
	if options.TLS.Provider != "" {
		if err := unstructured.SetNestedField(current, options.TLS.Provider, "global", "rbac", "tls", "provider"); err != nil {
			return nil, chartAuthSettings{}, err
		}
	}
	if target.provider == authz.TLSProviderExternal && target.mode != authz.ModeOff {
		i.logInfo("Warning: external TLS requires operator encryption and integrity for EVERY connection, including storage and queues. Radius cannot verify this protection.")
	}
	deployedMode := authz.ModeOff
	if baseline != nil {
		deployedMode = baseline.mode
	}
	unverifiedEngine, err := checkInternalAuthProtocol(deployedMode, target.mode, selected, merged)
	if err != nil {
		return nil, chartAuthSettings{}, err
	}
	if unverifiedEngine {
		i.logInfo("Warning: de.image/de.tag select a deployment engine image this chart cannot verify for internal authentication protocol v%s. The engine must support it, or internal requests to and from it fail.", internalAuthProtocolVersion)
	}
	return merged, target, nil
}

// rollbackProviderMode compares the deployed and requested revisions before any operation lease.
func rollbackProviderMode(history []*releasev1.Release, revision int, kubeContext string) (authz.Mode, error) {
	deployed := lastDeployedRevision(history)
	var target *releasev1.Release
	for _, rel := range history {
		if rel == nil {
			continue
		}
		if rel.Version == revision {
			target = rel
		}
	}
	if deployed == nil {
		return "", errors.New("cannot establish deployed TLS provider: no deployed Radius revision")
	}
	if target == nil {
		return "", fmt.Errorf("rollback revision %d not found", revision)
	}
	old, err := historicalProviderSettings(deployed)
	if err != nil {
		return "", err
	}
	next, err := historicalProviderSettings(target)
	if err != nil {
		return "", err
	}
	if old.provider != next.provider {
		return "", fmt.Errorf("rollback cannot change the TLS provider from %s to %s; run %s, which stops Radius while the provider changes.%s",
			old.provider, next.provider, radUpgradeCommand(&kubeContext, fmt.Sprintf("--tls-provider %s --%s", next.provider, confirmProviderOutageFlag)),
			UnnamedContextGuidance(kubeContext))
	}
	if latest := latestRevision(history); revisionStatus(latest).IsPending() {
		pending, err := historicalProviderSettings(latest)
		if err != nil {
			return "", fmt.Errorf("cannot determine pending internal authentication mode while another operation is in progress on the Radius release: %w", err)
		}
		if old.mode != authz.ModeOff || next.mode != authz.ModeOff || pending.mode != authz.ModeOff {
			return "", errors.New("cannot roll back while internal authentication is active: another operation is in progress on the Radius release")
		}
	}
	if old.mode != authz.ModeOff || next.mode != authz.ModeOff {
		if _, err := checkInternalAuthProtocol(old.mode, next.mode, target.Chart, resolveEffectiveChartValues(target.Chart.Values, nil, target.Config)); err != nil {
			return "", err
		}
	}
	return next.mode, nil
}

func historicalProviderSettings(rel *releasev1.Release) (chartAuthSettings, error) {
	if err := validateProviderRevision(rel); err != nil {
		return chartAuthSettings{}, err
	}
	if !storedProviderHonored(rel.Chart) {
		// Pre-authorization charts could save flags they never interpreted.
		// Use the same manifest-first mode as the rollback trust path.
		mode, err := servedAuthzMode(rel)
		return chartAuthSettings{mode, authz.TLSProviderRadius}, err
	}
	return radiusActionSettings(rel.Chart, rel.Config, nil, ChartOptions{Namespace: rel.Namespace, ReleaseName: rel.Name}, true)
}

func validateProviderRevision(rel *releasev1.Release) error {
	if rel.Chart == nil {
		return errors.New("cannot establish TLS provider: missing Radius chart")
	}
	if _, _, err := providerValue(rel.Chart.Values); err != nil {
		return err
	}
	_, _, err := providerValue(rel.Config)
	return err
}

func providerTransitionProtocol(selected *chart.Chart) string {
	if selected == nil || selected.Metadata == nil {
		return ""
	}
	return selected.Metadata.Annotations["radius.io/provider-transition-protocol"]
}
