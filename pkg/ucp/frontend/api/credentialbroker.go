// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	azcred "github.com/radius-project/radius/pkg/azure/credential"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/internal/broker"
	"github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
)

// kubernetesClients are UCP's own in-cluster clients. Tokens creates TokenRequests and keeps the
// template RoleBindings; Runtime reads the control-plane objects remote target authorization checks.
// Config is their configuration.
type kubernetesClients struct {
	Tokens  kubernetes.Interface
	Runtime runtime_client.Client
	Config  *rest.Config
}

func inClusterKubernetesClients() (kubernetesClients, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return kubernetesClients{}, fmt.Errorf("create in-cluster Kubernetes issuer configuration: %w", err)
	}
	tokens, err := kubernetes.NewForConfig(config)
	if err != nil {
		return kubernetesClients{}, fmt.Errorf("create Kubernetes issuer client: %w", err)
	}
	runtime, err := kubeutil.NewRuntimeClient(config)
	if err != nil {
		return kubernetesClients{}, fmt.Errorf("create Kubernetes issuer runtime client: %w", err)
	}
	return kubernetesClients{Tokens: tokens, Runtime: runtime, Config: config}, nil
}

// initializeCredentialBroker builds the internal token broker. It is built
// only in enforce mode: off and dryRun bind no execution records for a grant,
// so consumers keep reading registered credentials. A configuration that
// enables no issuer builds no broker, so its paths return 503 rather than
// issuing anything.
func (s *Service) initializeCredentialBroker(ctx context.Context) error {
	if s.options.Config.Authorization.EffectiveMode() != authz.ModeEnforce {
		return nil
	}
	options, err := s.credentialBrokerOptions(ctx)
	if err != nil {
		return err
	}
	if options.AWS == nil && options.Azure == nil && options.ControlPlane == nil && options.RemoteTarget == nil {
		return nil
	}
	b, err := broker.New(options)
	if err != nil {
		return err
	}
	s.credentialBroker = broker.NewHandler(b)
	if s.options.AWSPlaneIssuer != nil {
		s.options.AWSPlaneIssuer.Set(b)
	}
	if options.ControlPlane != nil || options.RemoteTarget != nil {
		go sweepTemplateIdentities(ctx, b, templateSweepInterval)
	}
	if options.RemoteTarget != nil {
		go prepareRemoteTarget(ctx, b, remoteTargetPrepareBackoff)
	}
	return nil
}

// remoteTargetPrepareBackoff bounds how often UCP retries preparing a remote target at startup.
var remoteTargetPrepareBackoff = wait.Backoff{Duration: 5 * time.Second, Factor: 2, Jitter: 0.1, Cap: 5 * time.Minute, Steps: math.MaxInt32}

// prepareRemoteTarget provisions the remote target's identities and checks the target kubeconfig's
// permissions at startup, retrying with backoff until it succeeds or ctx ends. It doesn't block
// readiness: requests run the same check, and fail with TargetClusterNotReady until it passes.
func prepareRemoteTarget(ctx context.Context, b *broker.Broker, backoff wait.Backoff) {
	logger := ucplog.FromContextOrDiscard(ctx)
	for {
		err := b.PrepareRemoteTarget(ctx)
		if err == nil {
			logger.Info("Remote target cluster is ready for component authorization")
			return
		}
		if ctx.Err() != nil {
			return
		}
		logger.Error(err, "Remote target cluster is not ready for component authorization; retrying")
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff.Step()):
		}
	}
}

// targetProvisioning converts the configured target RBAC into the broker's form.
func targetProvisioning(config *ucp.RemoteTargetProvisioningConfig) broker.TargetProvisioning {
	if config == nil {
		return broker.TargetProvisioning{}
	}
	rules := make([]rbacv1.PolicyRule, 0, len(config.TemplateRules))
	for _, rule := range config.TemplateRules {
		rules = append(rules, rbacv1.PolicyRule{
			APIGroups:       rule.APIGroups,
			Resources:       rule.Resources,
			ResourceNames:   rule.ResourceNames,
			NonResourceURLs: rule.NonResourceURLs,
			Verbs:           rule.Verbs,
		})
	}
	return broker.TargetProvisioning{RecipeClusterRole: config.RecipeClusterRole, TemplateRules: rules}
}

// templateSweepInterval is how often UCP removes the template identities of deleted environments.
const templateSweepInterval = 10 * time.Minute

// sweepTemplateIdentities removes deleted environments' template service accounts and bindings
// at startup and then every interval until ctx ends. Failures are logged and retried next time.
func sweepTemplateIdentities(ctx context.Context, b *broker.Broker, interval time.Duration) {
	logger := ucplog.FromContextOrDiscard(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := b.SweepTemplateIdentities(ctx); err != nil && ctx.Err() == nil {
			logger.Error(err, "Failed to remove the template identities of deleted environments")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// credentialBrokerOptions builds the enabled issuers. Records are read from UCP's database, but
// environments are read from the owning component's store, the same one data access uses.
func (s *Service) credentialBrokerOptions(ctx context.Context) (broker.Options, error) {
	config := s.options.Config.CredentialBroker
	if config.AWS == nil || config.Azure == nil {
		return broker.Options{}, errors.New("credentialBroker.aws and credentialBroker.azure must be configured in authorization mode enforce")
	}
	identity, err := dataaccess.NewContextIdentity(s.options.Config.Authorization.Namespace)
	if err != nil {
		return broker.Options{}, err
	}
	kubernetesEnabled := config.Kubernetes != nil && config.Kubernetes.Enabled
	if !config.AWS.Enabled && !config.Azure.Enabled && !kubernetesEnabled {
		return broker.Options{}, nil
	}
	if (config.AWS.Enabled || config.Azure.Enabled) && s.options.Config.Identity.AuthMethod != ucp.AuthUCPCredential {
		return broker.Options{}, fmt.Errorf("credential broker cloud issuers require identity.authMethod %q", ucp.AuthUCPCredential)
	}

	options := broker.Options{Identity: identity, Now: time.Now, Authorization: s.options.Config.Authorization}
	if config.AWS.Enabled {
		provider, err := sdk_cred.NewAWSCredentialProvider(s.options.SecretProvider, s.options.UCP, &aztoken.AnonymousCredential{})
		if err != nil {
			return broker.Options{}, fmt.Errorf("create AWS credential provider: %w", err)
		}
		options.AWS, err = broker.NewSTSIssuer(broker.STSIssuerOptions{Provider: provider})
		if err != nil {
			return broker.Options{}, err
		}
	}
	if config.Azure.Enabled {
		provider, err := sdk_cred.NewAzureCredentialProvider(s.options.SecretProvider, s.options.UCP, &aztoken.AnonymousCredential{})
		if err != nil {
			return broker.Options{}, fmt.Errorf("create Azure credential provider: %w", err)
		}
		// An empty token file path uses AZURE_FEDERATED_TOKEN_FILE, which the
		// workload identity webhook sets on the UCP pod.
		options.Azure, err = azcred.NewUCPCredential(azcred.UCPCredentialOptions{Provider: provider})
		if err != nil {
			return broker.Options{}, err
		}
	}
	if kubernetesEnabled {
		if err := s.kubernetesIssuers(config.Kubernetes, &options); err != nil {
			return broker.Options{}, err
		}
	}

	db, err := s.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return broker.Options{}, err
	}
	// Delete-only work needs the owned-output inventory to authorize the AWS plane.
	store := execution.NewStore(db, time.Now)
	options.Reader, options.Inventory = store.Reader, store.InventoryReader
	options.Database, err = s.componentBackends(ctx)
	if err != nil {
		return broker.Options{}, err
	}
	return options, nil
}

// kubernetesIssuers sets the control-plane issuer, or the remote target issuer when a target
// kubeconfig is configured.
func (s *Service) kubernetesIssuers(config *ucp.KubernetesIssuerConfig, options *broker.Options) error {
	remote := config.RemoteTarget
	if remote != nil && (remote.Kubeconfig == "" || remote.Namespace == "") {
		return errors.New("credentialBroker.kubernetes.remoteTarget requires kubeconfig and namespace")
	}
	clients, err := s.kubernetesClients()
	if err != nil {
		return err
	}
	templateNamespace := cmp.Or(config.TemplateNamespace, broker.DefaultTemplateNamespace)
	if remote != nil {
		options.RemoteTarget, err = broker.NewRemoteTargetFromKubeconfig(remote.Kubeconfig, clients.Runtime, broker.TargetIdentities{
			Namespace:             remote.Namespace,
			RecipeServiceAccount:  broker.RecipeServiceAccount,
			TemplateNamespace:     templateNamespace,
			Provisioning:          targetProvisioning(remote.Provisioning),
			ControlPlaneNamespace: s.options.Config.Authorization.EffectiveControlPlaneNamespace(),
		})
		return err
	}
	options.ControlPlane, err = broker.NewControlPlaneIssuer(clients.Tokens, clients.Config, s.options.Config.Authorization.EffectiveControlPlaneNamespace(), templateNamespace)
	return err
}
