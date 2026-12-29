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

package authz

import (
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"go.yaml.in/yaml/v3"
)

// RequireInternalAuth is the prerequisite for enabling user RBAC. Engine
// authentication follows the same mode as Radius internal authentication.
func RequireInternalAuth(mode Mode) error {
	parsed, err := ParseMode(string(mode))
	if err != nil {
		return err
	}
	if parsed == ModeOff {
		return errors.New("user RBAC requires internal authentication for Radius and the deployment engine; set global.rbac.dryRun=true or global.rbac.enabled=true")
	}
	return nil
}

// Mode is the authorization mode of a Radius installation.
type Mode string

const (
	// ModeOff disables authorization checks. This is the default.
	ModeOff Mode = "off"

	// ModeDryRun runs authorization checks and logs denials without rejecting requests.
	ModeDryRun Mode = "dryRun"

	// ModeEnforce runs authorization checks and rejects denied requests.
	ModeEnforce Mode = "enforce"
)

// ParseMode parses an authorization mode. An empty string is ModeOff. Values are case-sensitive.
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case "", ModeOff:
		return ModeOff, nil
	case ModeDryRun, ModeEnforce:
		return Mode(s), nil
	default:
		return "", fmt.Errorf("invalid authorization mode %q: must be one of %q, %q, or %q", s, ModeOff, ModeDryRun, ModeEnforce)
	}
}

// UnmarshalYAML parses and validates a Mode from configuration.
func (m *Mode) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}

	parsed, err := ParseMode(s)
	if err != nil {
		return err
	}

	*m = parsed
	return nil
}

// Options is the authorization configuration shared by Radius services.
type Options struct {
	// Mode is the authorization mode. Defaults to ModeOff when unset.
	Mode Mode `yaml:"mode,omitempty"`

	// NamespaceMappings is the administrator-owned upper bound for controller targets.
	NamespaceMappings NamespaceMappings `yaml:"namespaceMappings,omitempty"`

	// GitOpsSources are the administrator-trusted Flux GitRepositories and the namespaces each
	// may write DeploymentTemplates to. Only the controller uses them.
	GitOpsSources GitOpsSources `yaml:"gitopsSources,omitempty"`

	// TLSProvider selects Radius server TLS or HTTP protected by the operator's encryption.
	// Both providers authenticate callers with receiver-scoped ServiceAccount tokens.
	TLSProvider TLSProvider `yaml:"tlsProvider,omitempty"`

	// PodSecurityLevel is the Pod Security level applied to environment namespaces when the mode is
	// not off. Defaults to PodSecurityLevelBaseline when unset.
	PodSecurityLevel PodSecurityLevel `yaml:"podSecurityLevel,omitempty"`

	// ControlPlaneNamespace is the namespace Radius is installed in. Radius never applies Pod Security
	// labels to it. Defaults to "radius-system" when unset.
	ControlPlaneNamespace string `yaml:"controlPlaneNamespace,omitempty"`

	// ControlPlaneSecrets are the names of the Radius control-plane Secrets in ControlPlaneNamespace.
	// Workloads Radius renders must not reference them.
	ControlPlaneSecrets []string `yaml:"controlPlaneSecrets,omitempty"`

	// TargetClusterIsDistinct is set only after comparing live cluster identities. It scopes
	// namespace protections and Pod Security labels to a verified deployment target, not a
	// configured kubeconfig or API-server address. It cannot be set through configuration.
	TargetClusterIsDistinct bool `yaml:"-" json:"-"`

	// CertificateDirectory is the directory that holds, for components that receive internal
	// calls, the server certificate and key (tls.crt and tls.key) from its <component>-spiffe Secret.
	// It also holds the Radius CA bundle (ca.crt) when CADirectory is unset. It is required
	// for receivers when the mode is not off and the TLS provider is Radius.
	CertificateDirectory string `yaml:"certificateDirectory,omitempty"`

	// CADirectory is the directory that holds the Radius CA bundle (ca.crt) that servers chain
	// to and clients verify servers against. Defaults to CertificateDirectory when unset.
	CADirectory string `yaml:"caDirectory,omitempty"`

	// TokenDirectory is the directory under which the component's projected ServiceAccount
	// tokens are mounted, one per receiver at <TokenDirectory>/<receiver>/token. It is
	// required for components that call another component when the mode is not off.
	TokenDirectory string `yaml:"tokenDirectory,omitempty"`

	// TrustDomain is the SPIFFE trust domain of Radius server certificates. Defaults to
	// "radius.internal" when unset.
	TrustDomain string `yaml:"trustDomain,omitempty"`

	// Namespace is the Radius namespace. Callers' ServiceAccounts and receivers' SPIFFE IDs
	// must be in it. It is required when the mode is not off.
	Namespace string `yaml:"namespace,omitempty"`
}

// TLSProvider selects who encrypts internal component connections.
type TLSProvider string

const (
	// TLSProviderRadius uses SPIFFE server certificates and the dedicated Radius CA.
	TLSProviderRadius TLSProvider = "radius"
	// TLSProviderExternal uses HTTP under operator-provided encryption.
	TLSProviderExternal TLSProvider = "external"
)

// UnmarshalYAML rejects unknown providers instead of silently choosing a transport.
func (p *TLSProvider) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	provider := TLSProvider(s)
	if provider != TLSProviderRadius && provider != TLSProviderExternal {
		return fmt.Errorf("invalid TLS provider %q: must be radius or external", s)
	}
	*p = provider
	return nil
}

// EffectiveTLSProvider returns the configured provider, defaulting to Radius.
func (o Options) EffectiveTLSProvider() TLSProvider {
	if o.TLSProvider == "" {
		return TLSProviderRadius
	}
	return o.TLSProvider
}

// ValidateTLSProvider also validates Options constructed without YAML decoding.
func (o Options) ValidateTLSProvider() error {
	if p := o.EffectiveTLSProvider(); p != TLSProviderRadius && p != TLSProviderExternal {
		return fmt.Errorf("invalid TLS provider %q: must be radius or external", p)
	}
	return nil
}

// EffectiveCADirectory returns CADirectory, or CertificateDirectory when it is unset.
func (o Options) EffectiveCADirectory() string {
	if o.CADirectory == "" {
		return o.CertificateDirectory
	}
	return o.CADirectory
}

// EffectiveMode returns the configured mode, or ModeOff when it is unset.
func (o Options) EffectiveMode() Mode {
	if o.Mode == "" {
		return ModeOff
	}

	return o.Mode
}

// LogMode logs the effective authorization mode. Services call it once at startup.
func LogMode(logger logr.Logger, options Options) {
	mode := options.EffectiveMode()
	logger.Info(fmt.Sprintf("authz mode=%s", mode), LogFieldMode, string(mode))
}
