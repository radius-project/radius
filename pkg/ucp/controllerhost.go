// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"context"
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	kube_rest "k8s.io/client-go/rest"
)

// ControllerClusterID names the control-plane cluster in controller source
// provenance. Controller sources are read only from the cluster UCP runs in.
const ControllerClusterID = "radius-control-plane"

// controllerReadTimeout bounds each live control-plane read.
const controllerReadTimeout = 30 * time.Second

// controlPlaneRESTConfig reads only the in-cluster service account. A local
// kubeconfig's current context may name another cluster, whose namespace UIDs
// would revoke this control plane's work, so an out-of-cluster UCP has no
// controller authority.
func controlPlaneRESTConfig() (*kube_rest.Config, error) {
	return kube_rest.InClusterConfig()
}

// newControllerHost builds the controller host when component authorization
// is not off. A construction failure is logged and returns nil, leaving
// controller execution unavailable without stopping UCP. azure and policy are
// the execution runtime's Azure metadata lookup and user-authorization
// overlay, so the host plans and checks controller work as the runtime does.
func newControllerHost(ctx context.Context, config *Config, db database.Client, loadConfig func() (*kube_rest.Config, error), azure execution.AzureMetadata, policy *authorization.PolicyRuntime) *execution.ControllerHost {
	if config.Authorization.EffectiveMode() == authz.ModeOff {
		return nil
	}
	host, err := buildControllerHost(config, db, loadConfig, azure, policy)
	if err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Controller execution authority unavailable")
		return nil
	}
	return host
}

func buildControllerHost(config *Config, db database.Client, loadConfig func() (*kube_rest.Config, error), azure execution.AzureMetadata, policy *authorization.PolicyRuntime) (*execution.ControllerHost, error) {
	restConfig, err := loadConfig()
	if err != nil {
		return nil, fmt.Errorf("get in-cluster control-plane Kubernetes config: %w", err)
	}
	restConfig.Timeout = controllerReadTimeout
	kubeutil.ApplyQPSAndBurst(restConfig, kubeutil.DefaultServerQPS, kubeutil.DefaultServerBurst)
	sources, err := kubeauthz.NewSourceVerifier(ControllerClusterID, restConfig)
	if err != nil {
		return nil, err
	}
	catalog, err := executionCatalog(config)
	if err != nil {
		return nil, fmt.Errorf("create controller catalog: %w", err)
	}
	options := execution.ControllerHostOptions{
		Store:         execution.NewStore(db, time.Now).WithNonEnforceConfirmation(config.ExecutionModeFence.ConfirmNonEnforceStopped),
		Catalog:       catalog,
		Sources:       sources,
		Authorization: config.Authorization,
		ClusterID:     ControllerClusterID,
		Now:           time.Now,
		Policy:        userPolicy(policy),
	}
	options.Work, options.SlotKey, options.Environments = controllerWork(config, db, catalog, azure)
	options.DefaultKubernetesNamespace = defaultKubernetesNamespace(config)
	return execution.NewControllerHost(options)
}

// controllerWork builds the deployment engine preflight resolver, slot key and
// environment reader from the same configuration as NewExecutionRuntime, so a
// controller record is planned as the runtime plans other work. A value UCP
// cannot build is left unset; the host then keeps issuance unavailable while it
// still publishes the mapping and revokes stale work. The slot key is only
// the mounted Secret; there is no default key.
func controllerWork(config *Config, db database.Client, catalog *authorization.Catalog, azure execution.AzureMetadata) (execution.WorkResolver, []byte, execution.EnvironmentScopes) {
	key, err := LoadExecutionSlotKey(config.ExecutionSlotKeyFile)
	if err != nil {
		key = nil
	}
	var environments execution.EnvironmentScopes
	if db != nil {
		if transport, err := NewDownstreamTransport(config); err == nil {
			if scopes, err := newEnvironmentScopes(db, transport, config.Routing.DefaultDownstreamEndpoint); err == nil {
				environments = scopes
			}
		}
	}
	var work execution.WorkResolver
	if resolver, err := newPreflightResolver(config, catalog); err == nil && resolver != nil {
		if registry, ok := environments.(*environmentScopes); ok {
			resolver.WithDelegationRegistry(registry)
		}
		work = resolver.WithAzureMetadata(azure)
	}
	return work, key, environments
}

// defaultKubernetesNamespace is the deployment target's default namespace,
// which the credential broker gives an environment written without one: the
// namespace the remote target kubeconfig's current context pins, else
// "default".
func defaultKubernetesNamespace(config *Config) string {
	if issuer := config.CredentialBroker.Kubernetes; issuer != nil && issuer.RemoteTarget != nil {
		return kubeutil.KubeconfigDefaultNamespace(issuer.RemoteTarget.Kubeconfig)
	}
	return kubeutil.KubeconfigDefaultNamespace("")
}

// controllerSource returns the controller source the execution runtime binds
// controller deployment PUTs against: the host's cluster ID and the single live
// verifier the host issues records with, so issuance and binding check the
// same source. A nil host returns the zero value, which leaves controller
// source records disabled rather than half configured.
func controllerSource(host *execution.ControllerHost) ControllerSource {
	sources := host.Sources()
	if sources == nil || sources.ClusterID == "" || sources.Verifier == nil {
		return ControllerSource{}
	}
	return ControllerSource{ClusterID: sources.ClusterID, Verifier: sources.Verifier}
}
