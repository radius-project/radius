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

package ucp

import (
	"bytes"
	"fmt"

	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/metrics/metricsservice"
	"github.com/radius-project/radius/pkg/components/profiler/profilerservice"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/components/trace/traceservice"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	ucpconfig "github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/upgrade/hashmigration"
	"go.yaml.in/yaml/v3"
)

// Config defines the configuration for the UCP server.
//
// For testability, all fields on this struct MUST be parsable from YAML without any further initialization required.
type Config struct {
	// AWS is the configuration for the AWS plane.
	AWS AWSConfig `yaml:"aws"`

	// Plugins configures the clouds plugins add.
	Plugins PluginsConfig `yaml:"plugins"`

	// Authorization is the configuration for internal component authorization.
	Authorization authz.Options `yaml:"authorization"`

	// CallerAuthentication configures verified Kubernetes request-header identity.
	// When both trust sources are absent, forwarded identity headers are rejected.
	CallerAuthentication *authorization.RequestHeaderOptions `yaml:"callerAuthentication,omitempty"`

	// KubernetesCallerAuthentication loads dedicated aggregation-proxy trust from
	// the cluster at startup. It is mutually exclusive with CallerAuthentication.
	KubernetesCallerAuthentication *authorization.KubernetesRequestHeaderOptions `yaml:"kubernetesCallerAuthentication,omitempty"`

	// UserAuthorization enables the user-facing policy runtime, not enforcement.
	UserAuthorization authorization.RuntimeOptions `yaml:"userAuthorization"`

	// CredentialBroker selects which token issuers the internal credential
	// broker serves. It is required in authorization mode enforce and ignored
	// otherwise.
	CredentialBroker CredentialBrokerConfig `yaml:"credentialBroker"`

	// Database is the configuration for the database used for resource data.
	Database databaseprovider.Options `yaml:"databaseProvider"`

	// ExecutionModeFence confirms the end of a component-authorization non-enforce latch.
	ExecutionModeFence ExecutionModeFenceConfig `yaml:"executionModeFence,omitempty"`

	// DataAccess configures the component-owned stores UCP's data-access service uses in enforce
	// mode. Each resource provider's data lives in its own store, reached only by UCP.
	DataAccess DataAccessConfig `yaml:"dataAccess,omitempty"`

	// ExecutionSlotKeyFile is the file that holds the HMAC key for the evidence of runtime slots
	// that read secret outputs. Defaults to the path where the Helm chart mounts the key. Set it
	// to use a different key file, such as when running UCP as a local process.
	ExecutionSlotKeyFile string `yaml:"executionSlotKeyFile,omitempty"`

	// ProviderRevocation lists the provider write paths UCP verifies are revoked before it
	// activates enforce. It is required in enforce mode and must be absent otherwise.
	ProviderRevocation ProviderRevocationConfig `yaml:"providerRevocation,omitempty"`

	// Environment is the configuration for the hosting environment.
	Environment hostoptions.EnvironmentOptions `yaml:"environment"`

	// Identity is the configuration for authenticating with external systems like Azure and AWS.
	Identity IdentityConfig `yaml:"identity"`

	// Initialization is the configuration for initializing the UCP server.
	Initialization InitializationConfig `yaml:"initialization"`

	// Logging is the configuration for the logging system.
	Logging ucplog.LoggingOptions `yaml:"logging"`

	// Metrics is the configuration for the metrics endpoint.
	Metrics metricsservice.Options `yaml:"metricsProvider"`

	// Profiler is the configuration for the profiler endpoint.
	Profiler profilerservice.Options `yaml:"profilerProvider"`

	// Routing is the configuration for UCP routing.
	Routing RoutingConfig `yaml:"routing"`

	// Queue is the configuration for the message queue.
	Queue queueprovider.QueueProviderOptions `yaml:"queueProvider"`
	// DataAccessQueues routes held operations to component queues. Absence denies
	// publication; it never falls back to UCP's privileged default queue.
	DataAccessQueues map[string]queueprovider.QueueProviderOptions `yaml:"dataAccessQueues,omitempty"`

	// Secrets is the configuration for the secret storage system.
	Secrets secretprovider.SecretProviderOptions `yaml:"secretProvider"`

	// Server is the configuration for the HTTP server.
	Server hostoptions.ServerOptions `yaml:"server"`

	// SHA256Migration is the configuration for the automatic migration of SHA-1-derived values.
	SHA256Migration hashmigration.Config `yaml:"sha256Migration"`

	// Tracing is the configuration for the tracing system.
	Tracing traceservice.Options `yaml:"tracerProvider"`

	// UCPConfig is the configuration for the connection to UCP.
	UCP ucpconfig.UCPOptions `yaml:"ucp"`

	// Worker is the configuration for the backend worker server.
	Worker hostoptions.WorkerServerOptions `yaml:"workerServer"`
}

// CredentialBrokerConfig configures the internal credential broker. Both
// issuers must be stated explicitly so that a missing block fails startup
// rather than silently changing who can obtain cloud tokens.
type CredentialBrokerConfig struct {
	// AWS configures the AWS token issuer.
	AWS *CredentialIssuerConfig `yaml:"aws"`
	// Azure configures the Azure token issuer.
	Azure *CredentialIssuerConfig `yaml:"azure"`
	// Kubernetes configures the Kubernetes service account token issuer. Nil disables it.
	Kubernetes *KubernetesIssuerConfig `yaml:"kubernetes,omitempty"`
}

// KubernetesIssuerConfig configures the broker's Kubernetes token issuer. It
// issues TokenRequest tokens for the template and recipe deployment identities
// with UCP's own in-cluster identity, so it needs no registered credential.
type KubernetesIssuerConfig struct {
	// Enabled issues tokens for the deployment identities.
	Enabled bool `yaml:"enabled"`
	// RemoteTarget issues tokens on a remote target cluster instead of the
	// control-plane cluster. Nil issues them on the control-plane cluster.
	RemoteTarget *RemoteTargetIssuerConfig `yaml:"remoteTarget,omitempty"`
	// TemplateNamespace holds the per-environment template service accounts on the
	// cluster tokens are issued for. Empty uses radius-deployers.
	TemplateNamespace string `yaml:"templateNamespace,omitempty"`
}

// RemoteTargetIssuerConfig locates the remote target cluster. Only UCP holds
// its kubeconfig.
type RemoteTargetIssuerConfig struct {
	// Kubeconfig is the path of the target cluster kubeconfig mounted into UCP.
	Kubeconfig string `yaml:"kubeconfig"`
	// Namespace is the target cluster namespace of the deployment identities.
	Namespace string `yaml:"namespace"`
	// Provisioning is what UCP creates on the target before it issues tokens there. Nil creates
	// nothing; UCP then only checks that the identities and the kubeconfig's permissions exist.
	Provisioning *RemoteTargetProvisioningConfig `yaml:"provisioning,omitempty"`
}

// RemoteTargetProvisioningConfig is the RBAC UCP creates on a remote target when the target
// kubeconfig may create it. The chart renders the same values it uses on the control-plane cluster.
type RemoteTargetProvisioningConfig struct {
	// RecipeClusterRole is the ClusterRole bound cluster-wide to the radius-recipe identity.
	// Empty binds nothing.
	RecipeClusterRole string `yaml:"recipeClusterRole,omitempty"`
	// TemplateRules are the rules of ClusterRole radius-template. Empty creates no ClusterRole.
	TemplateRules []PolicyRuleConfig `yaml:"templateRules,omitempty"`
}

// PolicyRuleConfig is a Kubernetes RBAC policy rule in UCP configuration.
type PolicyRuleConfig struct {
	APIGroups       []string `yaml:"apiGroups,omitempty"`
	Resources       []string `yaml:"resources,omitempty"`
	ResourceNames   []string `yaml:"resourceNames,omitempty"`
	NonResourceURLs []string `yaml:"nonResourceURLs,omitempty"`
	Verbs           []string `yaml:"verbs"`
}

// CredentialIssuerConfig configures one broker token issuer.
type CredentialIssuerConfig struct {
	// Enabled issues tokens from the registered UCP credential. It requires the
	// UCPCredential identity method.
	Enabled bool `yaml:"enabled"`
}

const (
	// AuthUCPCredential is the authentication method via UCP Credential API.
	AuthUCPCredential = "UCPCredential"

	// AuthDefault is the default authentication method, such as environment variables.
	AuthDefault = "default"
)

// Identity represents configuration options for authenticating with external systems like Azure and AWS.
type IdentityConfig struct {
	// AuthMethod represents the method of authentication for authenticating with external systems like Azure and AWS.
	AuthMethod string `yaml:"authMethod"`
}

// AWSConfig provides configuration for the AWS plane.
type AWSConfig struct {
	// FingerprintKeyFile is the file that holds the HMAC key for fingerprints of write-only AWS property values.
	// Defaults to the path where the Helm chart mounts the key. Set it to use a different key file, such as when
	// running UCP as a local process.
	FingerprintKeyFile string `yaml:"fingerprintKeyFile"`
}

// PluginsConfig configures the clouds plugins add.
type PluginsConfig struct {
	// StaticTokens are tokens UCP sends a plugin to call its cloud with, by the cloud's name, when no credential is
	// registered, such as {gcp: fake-token} for a plugin whose calls go to a fake. Never set them for a real cloud.
	StaticTokens map[string]string `yaml:"staticTokens"`
}

// ExecutionModeFenceConfig configures how enforce mode ends a non-enforce latch.
type ExecutionModeFenceConfig struct {
	// ConfirmNonEnforceStopped is the token of the current non-enforce latch. Set it only after
	// every UCP that served outside enforce mode has stopped and the work it forwarded has
	// finished. Resource providers are fenced by credential revocation, which must complete
	// before activation. Enforce mode then starts a new epoch on its first execution API request. A token from an earlier publication never matches, so a
	// later non-enforce UCP latches again. Empty never ends a latch.
	ConfirmNonEnforceStopped string `yaml:"confirmNonEnforceStopped,omitempty"`
}

// RoutingConfig provides configuration for UCP routing.
type RoutingConfig struct {
	// AuthenticateDeploymentEngine opts a compatible engine into receiver-token authentication.
	AuthenticateDeploymentEngine bool `yaml:"authenticateDeploymentEngine,omitempty"`

	// DefaultDownstreamEndpoint is the default destination when a resource provider does not provide a downstream endpoint.
	// In practice, this points to the URL of dynamic-rp.
	DefaultDownstreamEndpoint string `yaml:"defaultDownstreamEndpoint"`

	// ComponentOwners maps resource types to the component that owns them for internal component
	// authorization. It is read once at startup. Route URLs never assign an owner. A type no entry
	// covers is unowned unless RegisteredTypeOwner claims it.
	ComponentOwners []execution.ComponentOwnership `yaml:"componentOwners,omitempty"`

	// RegisteredTypeOwner is the component that serves DefaultDownstreamEndpoint. It owns each
	// resource type that ComponentOwners leaves unowned while UCP has that type registered for
	// default routing: a resource type record exists, and the provider's global location lists the
	// type without an address. Types registered at runtime, such as with `rad resource-type create`,
	// work without changing ComponentOwners or restarting UCP. The registration chooses only which
	// types the owner gets, never the owner. Empty disables registered type ownership.
	RegisteredTypeOwner string `yaml:"registeredTypeOwner,omitempty"`
}

// InitializeConfig defines the configuration for initializing the UCP server.
//
// This includes resources that are added to UCP's data on startup.
//
// TODO: this will be generalized as part of the UDT work. Right now it only
// handles planes, and we need to support other kinds of resources.
type InitializationConfig struct {
	// Planes is a list of planes to create at startup.
	Planes []Plane `yaml:"planes,omitempty"`

	// ManifestDirectory is the directory which contains manifests.
	ManifestDirectory string `yaml:"manifestDirectory"`
}

// Plane is a configuration entry for a plane resource. This is used to create a plane resource at startup.
type Plane struct {
	// ID is the resource ID of the plane.
	ID string `json:"id" yaml:"id"`

	// Type is the resource type of the plane.
	Type string `json:"type" yaml:"type"`

	// Name is the resource name of the plane.
	Name string `json:"name" yaml:"name"`

	// Properties is the properties of the plane.
	Properties PlaneProperties `json:"properties" yaml:"properties"`
}

// PlaneProperties represents the properties of a plane resource.
type PlaneProperties struct {
	// ResourceProviders is a map of resource provider namespaces to their respective addresses.
	//
	// This is part of legacy (non-UDT) support for planes and will be removed.
	ResourceProviders map[string]string `json:"resourceProviders" yaml:"resourceProviders"`

	// Kind is the legacy UCP plane type.
	Kind string `json:"kind" yaml:"kind"`

	// URL is the downsteam URL for the plane.
	URL string `json:"url" yaml:"url"`
}

// LoadConfig loads a Config from bytes.
func LoadConfig(bs []byte) (*Config, error) {
	decoder := yaml.NewDecoder(bytes.NewBuffer(bs))
	decoder.KnownFields(true)

	config := Config{}
	err := decoder.Decode(&config)
	if err != nil {
		return nil, err
	}
	if _, err := config.Authorization.NewNamespacePolicy(); err != nil {
		return nil, fmt.Errorf("invalid namespace mappings: %w", err)
	}
	if _, err := config.Authorization.NewGitOpsSourcePolicy(); err != nil {
		return nil, fmt.Errorf("invalid gitops sources: %w", err)
	}

	return &config, nil
}
