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
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/proxy"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/upgrade/hashmigration"
)

// ExecutionRuntimeOrFallback returns the installed runtime or a fail-closed
// runtime without adapters for frontends outside Off mode.
func ExecutionRuntimeOrFallback(options *Options) *execution.Runtime {
	mode := options.Config.Authorization.EffectiveMode()
	if mode == authz.ModeOff {
		return nil
	}
	if options.Execution != nil {
		return options.Execution
	}
	return execution.NewRuntime(execution.RuntimeOptions{
		ComponentMode: mode,
		Submitter:     authz.Identity{Component: "bicep-de", Namespace: options.Config.Authorization.Namespace}.String(),
	})
}

// NewExecutionRuntime builds the execution API runtime when component authorization is not off,
// and returns nil when it is off. Adapters UCP cannot build from its configuration are left unset
// so their APIs fail closed with execution.ErrAdapterUnavailable. The work adapter is the
// deployment engine's preflight endpoint, configured only when routing.authenticateDeploymentEngine
// is set and a radius plane names a Microsoft.Resources endpoint, matched by its lowercased
// canonical key. The same resolver resolves callbacks and child operations from persisted record state, so
// with it configured those APIs report no missing adapters.
// It sets no isolation readiness check, so even with every adapter present no execution API can
// activate or reuse an enforce epoch; UCP's production construction, newExecutionServices, supplies
// the provider revocation gate as that check.
//
// User authorization is an optional overlay, not an adapter. policy is nil unless
// userAuthorization.enabled is set; then no user check runs. Otherwise execution.CheckUser reads
// the mode from the policy runtime on every request, so Disabled skips the check.
//
// azure reads the Azure metadata a deployment's preflight needs; nil denies
// every deployment that names an Azure resource group.
//
// controller enables controller source records (see controllerSources). Its
// zero value leaves them disabled, so a controller deployment fails closed.
func NewExecutionRuntime(config *Config, db database.Client, policy *authorization.PolicyRuntime, azure execution.AzureMetadata, controller ControllerSource) (*execution.Runtime, error) {
	return newExecutionRuntime(config, db, policy, azure, controller, nil)
}

// newExecutionRuntime is NewExecutionRuntime with readiness as the runtime's isolation readiness
// check. A nil readiness fails every enforce execution mutation closed.
func newExecutionRuntime(config *Config, db database.Client, policy *authorization.PolicyRuntime, azure execution.AzureMetadata, controller ControllerSource, readiness func(context.Context) error) (*execution.Runtime, error) {
	mode := config.Authorization.EffectiveMode()
	if mode == authz.ModeOff {
		return nil, nil
	}
	catalog, err := executionCatalog(config)
	if err != nil {
		return nil, fmt.Errorf("create execution catalog: %w", err)
	}
	options := execution.RuntimeOptions{
		ComponentMode: mode,
		Catalog:       catalog,
		Dependencies:  dependency.NewResolver(),
		Submitter:     authz.Identity{Component: "bicep-de", Namespace: config.Authorization.Namespace}.String(),
		Now:           time.Now,

		IsolationReadiness: readiness,
	}
	// An earlier UCP does not know provider-request records, so they are not
	// issued while one runs. Outside a cluster there is no other release.
	if cluster := hashmigration.ClusterClient(); cluster != nil {
		options.ReleaseGate = hashmigration.NewReleaseGate(cluster, cmp.Or(config.Authorization.Namespace, hashmigration.DefaultNamespace), hashmigration.AppUCP)
	}
	sources, err := controllerSources(config, controller)
	if err != nil {
		return nil, err
	}
	if err := sources.Validate(options.Submitter); err != nil {
		return nil, fmt.Errorf("configure controller sources: %w", err)
	}
	options.Controller = sources
	options.Coverage = controller.Coverage
	// An invalid ownership table leaves the router missing, so the APIs that route fail closed
	// without changing whether UCP starts.
	if router, err := NewComponentRouter(config); err == nil {
		options.Router = router
	}
	if db != nil {
		options.Store = execution.NewStore(db, time.Now).WithNonEnforceConfirmation(config.ExecutionModeFence.ConfirmNonEnforceStopped)
		// An unusable downstream leaves the reader unset, so a cloud route
		// that needs an existing environment's scope fails closed.
		if transport, err := NewDownstreamTransport(config); err == nil {
			if environments, err := newEnvironmentScopes(db, transport, config.Routing.DefaultDownstreamEndpoint); err == nil {
				options.Environments = environments
			}
		}
	}
	options.DefaultKubernetesNamespace = defaultKubernetesNamespace(config)
	options.Policy = userPolicy(policy)
	// Like the router, an unusable engine configuration leaves the work adapter missing.
	if work, err := newPreflightResolver(config, catalog); err == nil && work != nil {
		options.Work = work.WithAzureMetadata(azure)
	}
	subjects, err := executionSubjects(config, options.Controller != nil)
	if err != nil {
		return nil, err
	}
	options.Subjects = subjects
	// Without a usable key, runtime slots that read secret outputs fail closed; nothing else
	// changes. NewOptions logs why.
	options.SlotKey, _ = LoadExecutionSlotKey(config.ExecutionSlotKeyFile)
	return execution.NewRuntime(options), nil
}

// executionSubjects resolves the principals execution records carry: callers'
// Kubernetes service accounts when the installation has an issuer and, with a
// controller, the namespace principals of its source records, which the
// Kubernetes resolver rejects.
func executionSubjects(config *Config, controller bool) (execution.SubjectResolver, error) {
	var subjects execution.SubjectResolver
	if issuer := kubernetesIssuer(config); issuer != "" {
		kubernetes, err := execution.NewKubernetesSubjectResolver(issuer)
		if err != nil {
			return nil, fmt.Errorf("create execution subject resolver: %w", err)
		}
		subjects = kubernetes
	}
	if controller {
		subjects = execution.ControllerSubjects(subjects)
	}
	return subjects, nil
}

// userPolicy avoids a typed-nil interface, so an unconfigured policy runtime
// means no user overlay.
func userPolicy(policy *authorization.PolicyRuntime) execution.PolicyEvaluator {
	if policy == nil {
		return nil
	}
	return policy
}

const (
	// ExecutionSlotKeySecretName is the Kubernetes Secret that holds the HMAC key for the evidence of
	// runtime slots that read secret outputs. The Helm chart creates it and mounts it read-only into UCP.
	ExecutionSlotKeySecretName = "radius-execution-slot-key" //nolint:gosec // This is a Secret name, not a credential.

	// DefaultExecutionSlotKeyFile is where the Helm chart mounts the key from ExecutionSlotKeySecretName.
	DefaultExecutionSlotKeyFile = "/var/secrets/execution-slot/key"
)

// LoadExecutionSlotKey reads the execution slot key from path, or DefaultExecutionSlotKeyFile when
// path is empty. A key shorter than execution.MinSlotKeyBytes is an error. Errors name the
// Kubernetes Secret the Helm chart mounts the key from, never the key.
func LoadExecutionSlotKey(path string) ([]byte, error) {
	if path == "" {
		path = DefaultExecutionSlotKeyFile
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read the execution slot key from the Kubernetes Secret %s mounted at %s: %w", ExecutionSlotKeySecretName, path, err)
	}
	if len(key) < execution.MinSlotKeyBytes {
		return nil, fmt.Errorf("invalid execution slot key in the Kubernetes Secret %s mounted at %s: it is %d bytes; it must be at least %d bytes",
			ExecutionSlotKeySecretName, path, len(key), execution.MinSlotKeyBytes)
	}
	return key, nil
}

// ControllerSource holds what UCP needs to accept controller source records
// beyond its own configuration: the trusted cluster ID that records pin, and
// the live check of a record's source. UCP has neither today; the controller
// integration supplies them.
type ControllerSource struct {
	ClusterID string
	Verifier  model.SourceVerifier
	// Coverage is the controller host's dryRun preview coverage, which the
	// runtime shares so source previews cover the controller's requests.
	Coverage *execution.PreviewCoverage
}

// controllerSources returns the controller allowed to submit source records,
// or nil when source is unset. The component is the controller's workload
// identity in the authorization namespace, like the deployment engine's.
// Setting only one of source's fields is an error, not a silent disable.
func controllerSources(config *Config, source ControllerSource) (*execution.ControllerSources, error) {
	if source.ClusterID == "" && source.Verifier == nil {
		return nil, nil
	}
	if source.ClusterID == "" || source.Verifier == nil {
		return nil, fmt.Errorf("controller sources require both a cluster ID and a source verifier")
	}
	return &execution.ControllerSources{
		Component: authz.Identity{Component: "controller", Namespace: config.Authorization.Namespace}.String(),
		ClusterID: source.ClusterID,
		Verifier:  source.Verifier,
	}, nil
}

// PublishExecutionModeFence latches in the mode fence that this UCP serves outside component
// authorization enforce mode, so no inventory owner from before it can authorize a delete once
// enforce resumes, and enforce cannot resume until an operator confirms the latch's token. UCP is
// the only publisher; resource providers are fenced by credential revocation. Callers publish
// before they serve; a failure must stop startup. The latch never expires, so it needs no renewal. In enforce mode it publishes nothing and only logs an unconfirmed latch, so an operator
// can read its token. It does nothing without a database.
func PublishExecutionModeFence(ctx context.Context, config *Config, db database.Client) error {
	if db == nil {
		return nil
	}
	logger := ucplog.FromContextOrDiscard(ctx)
	if config.Authorization.EffectiveMode() == authz.ModeEnforce {
		fence, _, err := model.ReadModeFence(ctx, db)
		confirmation := config.ExecutionModeFence.ConfirmNonEnforceStopped
		if err == nil && fence.Mode == model.FenceNonEnforce && fence.NonEnforceToken != confirmation {
			logger.Info("Execution APIs stay closed until every non-enforce UCP has stopped and "+
				"executionModeFence.confirmNonEnforceStopped is set to the latch token",
				"epoch", fence.Epoch, "token", fence.NonEnforceToken)
		}
		return nil
	}
	fence, err := model.PublishNonEnforce(ctx, db)
	if err != nil {
		return fmt.Errorf("publish execution mode fence: %w", err)
	}
	logger.Info("Published the non-enforce execution mode latch; enforce mode stays closed until "+
		"this UCP has stopped and the token is confirmed", "epoch", fence.Epoch, "token", fence.NonEnforceToken)
	return nil
}

// newPreflightResolver returns a resolver that preflights deployments with each radius plane's
// Microsoft.Resources endpoint, or nil when the deployment engine is not authenticated. Preflight
// results authorize work, so UCP trusts them only from an engine it authenticates.
func newPreflightResolver(config *Config, catalog *authorization.Catalog) (*execution.PreflightResolver, error) {
	if !config.Routing.AuthenticateDeploymentEngine {
		return nil, nil
	}
	accepted, unusable := preflightEndpoints(config)
	transport, err := newEngineTransport(config, accepted)
	if err != nil {
		return nil, err
	}
	clients := map[string]execution.PreflightClient{}
	for key, endpoint := range accepted {
		client, err := preflight.NewClient(endpoint, transport, 0)
		if err != nil {
			return nil, err
		}
		clients[key] = client
	}
	if len(clients) == 0 {
		return nil, nil
	}
	resolver, err := execution.NewPreflightResolver(clients, catalog, time.Now)
	if err != nil {
		return nil, err
	}
	return resolver.WithUnusablePlanes(unusable...), nil
}

// preflightEndpoints decides each plane in preflightPlanes once. accepted maps the planes that
// get a client to their endpoint: one that is unique, names the engine, has a sendable scheme
// and that the preflight client accepts. unusable lists the other planes. The clients and the
// transport's destinations both come from accepted.
func preflightEndpoints(config *Config) (accepted map[string]string, unusable []string) {
	accepted = map[string]string{}
	for key, plane := range preflightPlanes(config) {
		if _, err := preflight.ParseEndpoint(plane.endpoint); err != nil || !plane.unique ||
			!isEngineEndpoint(plane.endpoint, config.Authorization.Namespace) || !sendableScheme(config, plane.endpoint) {
			unusable = append(unusable, key)
			continue
		}
		accepted[key] = plane.endpoint
	}
	return accepted, unusable
}

// preflightPlane is the deployment engine endpoint that one radius plane declares.
type preflightPlane struct {
	endpoint string
	// unique is false when more than one entry declares the plane.
	unique bool
}

// preflightPlanes returns the radius planes that a deployment path can name and that declare a
// Microsoft.Resources endpoint, are declared more than once or declare that namespace under more
// than one spelling of its lowercased canonical key (execution.SameID), keyed by lowercase name. Plane
// names match without regard to ASCII case, so two entries for one name are ambiguous, whichever
// is valid, and the plane gets no client. Each plane is decided once, so whether work is
// available and which client a deployment selects come from the same table.
func preflightPlanes(config *Config) map[string]preflightPlane {
	planes := map[string]preflightPlane{}
	declared := map[string]bool{}
	for _, plane := range config.Initialization.Planes {
		name, ok := radiusPlaneName(plane.ID)
		if !ok || !execution.ValidPlaneName(name) {
			continue
		}
		key := strings.ToLower(name)
		if declared[key] {
			planes[key] = preflightPlane{}
			continue
		}
		declared[key] = true
		endpoint, ambiguous := EngineEndpoint(plane)
		if ambiguous {
			planes[key] = preflightPlane{}
		} else if endpoint != "" {
			planes[key] = preflightPlane{endpoint: endpoint, unique: true}
		}
	}
	return planes
}

// EngineEndpoint returns the plane's Microsoft.Resources endpoint. Provider namespaces match
// by their lowercased canonical keys, so ambiguous is true when the plane declares the namespace
// under more than one spelling; then the plane has no usable endpoint. It is the single matcher
// for the preflight and for the endpoint the initializer registers for the engine.
func EngineEndpoint(plane Plane) (endpoint string, ambiguous bool) {
	found := false
	for namespace, value := range plane.Properties.ResourceProviders {
		if !model.SameID(namespace, "Microsoft.Resources") {
			continue
		}
		if found {
			return "", true
		}
		found, endpoint = true, value
	}
	return endpoint, false
}

// newPreflightTransport returns the transport for the endpoints preflightEndpoints accepts.
func newPreflightTransport(config *Config) (http.RoundTripper, error) {
	accepted, _ := preflightEndpoints(config)
	return newEngineTransport(config, accepted)
}

// newEngineTransport returns a transport that sends requests only to the deployment engine, with
// the engine's projected token. A request to any other host fails without being sent, so a
// preflight is never answered by a downstream UCP does not authenticate as the engine. The
// external provider also admits only the hosts and ports of accepted, through every engine alias;
// the managed provider admits any port of an engine alias and verifies the engine's identity.
func newEngineTransport(config *Config, accepted map[string]string) (http.RoundTripper, error) {
	endpoints := slices.Sorted(maps.Values(accepted))
	transport, err := mtls.NewUpgradeTransport(config.Authorization, refuseTransport{}, []string{deploymentEngine}, endpoints...)
	if err != nil {
		return nil, err
	}
	return otelhttp.NewTransport(proxy.RestoreTrailers(transport)), nil
}

// deploymentEngine is the component name of the deployment engine.
const deploymentEngine = "bicep-de"

// isEngineEndpoint reports whether endpoint names the deployment engine by a DNS name its
// transport authenticates, as decided by that transport's own matcher, mtls.NormalizeComponentHost.
// A host that is not valid IDNA names no component.
func isEngineEndpoint(endpoint, namespace string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	_, component, err := mtls.NormalizeComponentHost(u.Hostname(), namespace, []string{deploymentEngine})
	return err == nil && component == deploymentEngine
}

// sendableScheme reports whether the deployment engine transport can send to endpoint's scheme.
// The external provider sends only http, under operator encryption, and never downgrades https,
// so an https engine with that provider would fail every request.
func sendableScheme(config *Config, endpoint string) bool {
	if config.Authorization.EffectiveTLSProvider() != authz.TLSProviderExternal {
		return true
	}
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "http"
}

// refuseTransport fails every request without sending it.
type refuseTransport struct{}

func (refuseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, fmt.Errorf("deployment preflight host %q is not the authenticated deployment engine", req.URL.Host)
}

// radiusPlaneName returns name for a /planes/radius/{name} plane ID.
func radiusPlaneName(id string) (string, bool) {
	const prefix = "/planes/radius/"
	if len(id) <= len(prefix) || !model.SameID(id[:len(prefix)], prefix) {
		return "", false
	}
	name := id[len(prefix):]
	return name, !strings.Contains(name, "/")
}

func kubernetesIssuer(config *Config) string {
	if config.KubernetesCallerAuthentication != nil {
		return config.KubernetesCallerAuthentication.KubernetesIssuer
	}
	if config.CallerAuthentication != nil {
		return config.CallerAuthentication.KubernetesIssuer
	}
	return ""
}
