// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// minKubernetesDuration is the shortest token the TokenRequest API issues.
	// A token may outlive a record that expires sooner.
	minKubernetesDuration = 10 * time.Minute

	// DefaultMaxKubernetesDuration is the default Kubernetes token lifetime cap.
	DefaultMaxKubernetesDuration = time.Hour
)

// KubernetesIdentity names the deployment identity a token is issued for.
type KubernetesIdentity string

const (
	// KubernetesTemplateIdentity deploys the resources a template declares.
	KubernetesTemplateIdentity KubernetesIdentity = "template"
	// KubernetesRecipeIdentity runs a pinned recipe.
	KubernetesRecipeIdentity KubernetesIdentity = "recipe"
)

// KubernetesIssueRequest is what the broker asks a Kubernetes issuer for, after
// the holder check and target protection.
type KubernetesIssueRequest struct {
	Identity KubernetesIdentity
	// Environment is the record's environment ID. The template identity is per environment.
	Environment string
	// Namespace is the environment namespace the token is for.
	Namespace string
	// NamespaceUID is the UID Applications RP recorded when UCP created Namespace
	// for the environment, or "" when Radius did not create it.
	NamespaceUID string
	// ApplicationNamespace is the resolved namespace of the record's
	// application when it differs from Namespace, and only for the template
	// identity. Templates deploy the application's resources there.
	ApplicationNamespace string
	// ApplicationNamespaceUID is the UID Applications RP recorded when it created
	// ApplicationNamespace, or "" when it did not create it.
	ApplicationNamespaceUID string
	Duration                time.Duration
}

// KubernetesIssuedToken is a token from a Kubernetes issuer. An empty Endpoint
// means the control-plane cluster, reached through the consumer's in-cluster
// configuration.
type KubernetesIssuedToken struct {
	Token               string
	ExpirationTimestamp time.Time
	ServiceAccount      string
	Namespace           string
	Endpoint            credentialbroker.KubernetesEndpoint
}

// KubernetesIssuer issues a service account token for a deployment identity.
type KubernetesIssuer interface {
	IssueKubernetes(ctx context.Context, request KubernetesIssueRequest) (KubernetesIssuedToken, error)
}

// TargetAuthorizationFunc has the contract of kubeutil.DeploymentTargetAuthorization:
// it sets TargetClusterIsDistinct only after comparing live cluster identities,
// and returns an error when an identity cannot be read.
type TargetAuthorizationFunc func(ctx context.Context, opts authz.Options, namespace string) (authz.Options, error)

// TargetIdentities are the remote target's deployment service accounts. The
// broker creates RecipeServiceAccount in Namespace and binds it as Provisioning
// says, when the target kubeconfig may; otherwise the cluster operator does. The
// broker creates each environment's template service account in
// TemplateNamespace on the target, and binds it in the environment namespace and
// in application namespaces Radius created for that environment.
type TargetIdentities struct {
	Namespace            string
	RecipeServiceAccount string
	TemplateNamespace    string
	Provisioning         TargetProvisioning
	// ControlPlaneNamespace is the control-plane namespace. With the control-plane cluster's
	// identity it tells this installation's target objects apart from other installations'.
	ControlPlaneNamespace string
}

// RemoteTarget issues tokens on the remote target cluster. It is the only
// holder of the target kubeconfig: tokens use its address and CA, never its
// credential. See deploy/Chart/README.md for the RBAC that credential needs.
type RemoteTarget struct {
	tokens       kubernetes.Interface
	controlPlane runtime_client.Client
	target       runtime_client.Client
	endpoint     credentialbroker.KubernetesEndpoint
	identities   TargetIdentities
	templates    templateIdentities
	// defaultNamespace is the namespace the target kubeconfig's current
	// context pins, or empty.
	defaultNamespace string
	readiness        targetReadiness
	// install identifies this installation on the target; see installID. reconcile sets it
	// under the readiness mutex.
	install string
	now     func() time.Time
}

var _ KubernetesIssuer = (*RemoteTarget)(nil)

// NewRemoteTargetFromKubeconfig loads the target kubeconfig at path, such as
// the one named by kubeutil.TargetKubeconfigEnvVar. controlPlane reads the
// control-plane cluster's identity.
func NewRemoteTargetFromKubeconfig(path string, controlPlane runtime_client.Client, identities TargetIdentities) (*RemoteTarget, error) {
	config, err := kubeutil.NewClientConfigForTargetCluster(path)
	if err != nil {
		return nil, fmt.Errorf("load remote target kubeconfig: %w", err)
	}
	target, err := NewRemoteTarget(config, controlPlane, identities)
	if err != nil {
		return nil, err
	}
	target.defaultNamespace = kubeutil.KubeconfigDefaultNamespace(path)
	return target, nil
}

// NewRemoteTarget requires a TLS-verified https target. It does not contact it.
func NewRemoteTarget(config *rest.Config, controlPlane runtime_client.Client, identities TargetIdentities) (*RemoteTarget, error) {
	if config == nil {
		return nil, errors.New("remote target requires a client configuration")
	}
	if config.Insecure {
		return nil, errors.New("remote target must verify the API server certificate")
	}
	server, _, err := rest.DefaultServerUrlFor(config)
	if err != nil {
		return nil, fmt.Errorf("parse remote target server: %w", err)
	}
	if server.Scheme != "https" {
		return nil, errors.New("remote target server must use https")
	}
	ca := config.CAData
	if len(ca) == 0 && config.CAFile != "" {
		if ca, err = os.ReadFile(config.CAFile); err != nil {
			return nil, fmt.Errorf("read remote target CA: %w", err)
		}
	}
	tokens, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create remote target client: %w", err)
	}
	target, err := kubeutil.NewRuntimeClient(config)
	if err != nil {
		return nil, fmt.Errorf("create remote target client: %w", err)
	}
	endpoint := credentialbroker.KubernetesEndpoint{
		Server:                   (&url.URL{Scheme: server.Scheme, Host: server.Host, Path: server.Path}).String(),
		CertificateAuthorityData: ca, TLSServerName: config.ServerName,
	}
	return newRemoteTarget(tokens, tokenClientFor(config), controlPlane, target, endpoint, identities)
}

// newRemoteTarget returns a remote target whose kubeconfig client is tokens; tokenClient reaches
// the same API server with an issued template token.
func newRemoteTarget(tokens kubernetes.Interface, tokenClient func(token string) (kubernetes.Interface, error), controlPlane, target runtime_client.Client,
	endpoint credentialbroker.KubernetesEndpoint, identities TargetIdentities) (*RemoteTarget, error) {
	if tokens == nil || tokenClient == nil || controlPlane == nil || target == nil {
		return nil, errors.New("remote target requires control-plane and target clients")
	}
	if identities.TemplateNamespace == "" {
		identities.TemplateNamespace = DefaultTemplateNamespace
	}
	for _, namespace := range []string{identities.Namespace, identities.TemplateNamespace} {
		if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
			return nil, fmt.Errorf("remote target identity namespace %q is invalid", namespace)
		}
	}
	if errs := validation.IsDNS1123Subdomain(identities.RecipeServiceAccount); len(errs) > 0 {
		return nil, fmt.Errorf("remote target service account %q is invalid", identities.RecipeServiceAccount)
	}
	if identities.Namespace == identities.TemplateNamespace && strings.HasPrefix(identities.RecipeServiceAccount, TemplateServiceAccountPrefix) {
		return nil, errors.New("remote target recipe identity must not use the template service account prefix")
	}
	return &RemoteTarget{
		tokens: tokens, controlPlane: controlPlane, target: target, endpoint: endpoint, identities: identities,
		templates: templateIdentities{client: tokens, namespace: identities.TemplateNamespace, createNamespace: true, tokenClient: tokenClient},
		now:       time.Now,
	}, nil
}

// authorize is the default TargetAuthorizationFunc. Without a remote target it
// passes no clients, so a mounted target kubeconfig fails closed.
func (r *RemoteTarget) authorize(ctx context.Context, opts authz.Options, namespace string) (authz.Options, error) {
	if r == nil {
		return kubeutil.DeploymentTargetAuthorization(ctx, opts, nil, nil, "", "", namespace)
	}
	return kubeutil.DeploymentTargetAuthorization(ctx, opts, r.controlPlane, r.target, "", "", namespace)
}

// IssueKubernetes requests a token for the identity's service account for the
// target API server's default audience. The token's permissions are that
// identity's RBAC on the target. For the template identity it first readies the
// environment's service account and bindings on the target, and returns the token
// once the target API server enforces those bindings; see awaitAccess.
func (r *RemoteTarget) IssueKubernetes(ctx context.Context, request KubernetesIssueRequest) (KubernetesIssuedToken, error) {
	namespace, name := r.identities.Namespace, r.identities.RecipeServiceAccount
	var bound []string
	switch request.Identity {
	case KubernetesTemplateIdentity:
		var err error
		namespace = r.identities.TemplateNamespace
		name, bound, err = r.templates.prepare(ctx, request, func(target string) error {
			if target == r.identities.Namespace {
				return fmt.Errorf("the template identity cannot deploy into the identity namespace %s", target)
			}
			return nil
		})
		if notReady := issuanceNotReady("", "", err); notReady != nil {
			return KubernetesIssuedToken{}, notReady
		}
		if err != nil {
			return KubernetesIssuedToken{}, err
		}
	case KubernetesRecipeIdentity:
	default:
		return KubernetesIssuedToken{}, fmt.Errorf("unknown Kubernetes identity %q", request.Identity)
	}
	issued, err := requestToken(ctx, r.tokens, namespace, name, request.Duration)
	if err != nil {
		return KubernetesIssuedToken{}, remoteTokenError(namespace, name, err)
	}
	if err := r.templates.awaitAccess(ctx, issued.Status.Token, bound); err != nil {
		return KubernetesIssuedToken{}, err
	}
	return KubernetesIssuedToken{
		Token: issued.Status.Token, ExpirationTimestamp: issued.Status.ExpirationTimestamp.Time,
		ServiceAccount: "system:serviceaccount:" + namespace + ":" + name,
		Namespace:      request.Namespace, Endpoint: r.endpoint,
	}, nil
}

// sweepTemplateIdentities removes the target template identities of deleted environments, and
// the recipe grants this installation no longer uses, such as one an old UCP pod recreated
// during a rollout that changed identityNamespace.
func (r *RemoteTarget) sweepTemplateIdentities(ctx context.Context, exists EnvironmentExistsFunc) error {
	return errors.Join(r.templates.sweep(ctx, exists), r.sweepRecipeGrants(ctx))
}

// sweepRecipeGrants prunes the recipe grants of a ready target. Until the target is ready, the
// readiness check prunes them.
func (r *RemoteTarget) sweepRecipeGrants(ctx context.Context) error {
	r.readiness.mu.Lock()
	defer r.readiness.mu.Unlock()
	if !r.readiness.ready {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, targetReadinessTimeout)
	defer cancel()
	report := &TargetNotReadyError{}
	// The readiness check already required list permission when this installation owns the
	// recipe service account, so the sweep doesn't read the account again.
	if err := r.pruneRecipeBindings(ctx, report, false); err != nil {
		return err
	}
	if !report.empty() {
		return report
	}
	return nil
}

// remoteTokenError reports a refused token request for the target service account. A missing
// account or permission wraps a *TargetNotReadyError, which the caller receives.
func remoteTokenError(namespace, name string, err error) error {
	if notReady := issuanceNotReady(namespace, name, err); notReady != nil {
		return notReady
	}
	return fmt.Errorf("request token for service account %s/%s on the remote target: %w", namespace, name, err)
}

// KubernetesToken issues a service account token for the current holder's
// deployment identity: the recipe identity when the held operation's origin is
// a recipe, otherwise the template identity. A provider-requested recipe's
// origin is template (see execution.OriginFor), so it deploys as the identity
// its provider later deletes the recipe's outputs with. The token is never for the control-plane
// namespace on the control-plane cluster, and a remote target must be proven a
// separate cluster by distinct live kube-system UIDs on every issuance. The
// lifetime is capped at record expiry, but never below the TokenRequest
// minimum of 10 minutes; a token outlives a revocation after issuance.
func (b *Broker) KubernetesToken(ctx context.Context, grant credentialbroker.Grant) (*credentialbroker.KubernetesToken, error) {
	work, read, err := b.admit(ctx, grant)
	if err != nil {
		return nil, err
	}
	if b.remoteTarget == nil && b.controlPlane == nil {
		return nil, deny(work, v1.CodeAuthorizationUnavailable, errors.New("kubernetes credential issuance is not configured"))
	}
	identity, err := kubernetesIdentity(read.Operation)
	if err != nil {
		return nil, deny(work, v1.CodeAuthorizationUnavailable, err)
	}
	approval, err := b.scopedApproval(ctx, read, work)
	if err != nil {
		return nil, denyScope(work, err)
	}
	environment, err := b.environmentNamespace(ctx, approval.Environment)
	if pending, ok := unsavedEnvironmentNamespace(identity, read.Record.Approval, approval.Environment); ok && errors.Is(err, &database.ErrNotFound{}) {
		environment, err = pending, nil
	}
	if err != nil {
		return nil, denyScope(work, err)
	}
	namespace := environment.name
	var application resolvedNamespace
	if identity == KubernetesTemplateIdentity {
		if application, err = b.applicationNamespace(ctx, approval, namespace); err != nil {
			return nil, denyScope(work, err)
		}
	}
	// The deployment engine uses its deployment's template identity only for
	// Bicep `extension kubernetes` resources, which UCP approved only in the
	// namespaces the record carries: the environment's, or for a
	// provider-requested recipe, also its application's.
	if identity == KubernetesTemplateIdentity && execution.SameID(read.Operation.Approval.Action, execution.NestedDeploymentAction) &&
		!slices.Contains(approval.KubernetesNamespaces, namespace) &&
		(application.name == "" || !slices.Contains(approval.KubernetesNamespaces, application.name)) {
		return nil, deny(work, v1.CodeCredentialIssuanceDenied, errors.New("the deployment has no approved Kubernetes extension resource in the environment or application namespace"))
	}
	// The deployment engine deploys a Kubernetes extension resource only in the namespace the
	// token names, so a deployment whose resources UCP approved only in its application's
	// namespace, such as a provider-requested recipe's, is issued for that namespace.
	tokenNamespace := namespace
	if identity == KubernetesTemplateIdentity && application.name != "" && len(approval.KubernetesNamespaces) > 0 &&
		!slices.Contains(approval.KubernetesNamespaces, namespace) && slices.Contains(approval.KubernetesNamespaces, application.name) {
		tokenNamespace = application.name
	}

	// Compare cluster identities for the control-plane namespace so that the
	// comparison always runs when a target kubeconfig is configured.
	opts, err := b.identifyTarget(ctx)
	if err != nil {
		return nil, b.targetNotReady(work.Input.Method, work.Input.Path, err)
	}
	issuer := b.controlPlane
	if b.remoteTarget != nil {
		if !opts.TargetClusterIsDistinct {
			return nil, deny(work, v1.CodeCredentialIssuanceDenied, errTargetIsControlPlane)
		}
		if err := b.remoteTarget.ready(ctx, distinctProven); err != nil {
			return nil, b.targetNotReady(work.Input.Method, work.Input.Path, err)
		}
		issuer = b.remoteTarget
	}
	if opts.IsControlPlaneNamespace(namespace) {
		return nil, deny(work, v1.CodeCredentialIssuanceDenied, errors.New("environment namespace is the control-plane namespace"))
	}
	if application.name != "" && opts.IsControlPlaneNamespace(application.name) {
		return nil, deny(work, v1.CodeCredentialIssuanceDenied, errors.New("application namespace is the control-plane namespace"))
	}

	issued, err := issuer.IssueKubernetes(ctx, KubernetesIssueRequest{
		Identity: identity, Environment: approval.Environment, Namespace: namespace, NamespaceUID: environment.uid,
		ApplicationNamespace: application.name, ApplicationNamespaceUID: application.uid,
		Duration: b.tokenDuration(read.Record.ExpiresAt, b.maxKubernetesDuration, minKubernetesDuration),
	})
	if errors.Is(err, errTemplateIdentityConflict) {
		return nil, deny(work, v1.CodeCredentialIssuanceDenied, err)
	}
	if notReady := (*TargetNotReadyError)(nil); b.remoteTarget != nil && errors.As(err, &notReady) {
		b.remoteTarget.invalidate()
		return nil, deny(work, v1.CodeTargetClusterNotReady, err)
	}
	if err != nil {
		return nil, fmt.Errorf("issue Kubernetes token: %w", err)
	}
	if issued.Token == "" || issued.ExpirationTimestamp.IsZero() || issued.ServiceAccount == "" {
		return nil, errors.New("kubernetes issuer returned an incomplete token")
	}
	return &credentialbroker.KubernetesToken{
		Token: issued.Token, ExpirationTimestamp: issued.ExpirationTimestamp, Endpoint: issued.Endpoint,
		Namespace: tokenNamespace, ServiceAccount: issued.ServiceAccount,
	}, nil
}

// kubernetesIdentity selects the deployment identity from the held operation's
// UCP-written origin only. It never reads the record's approval, so a missing
// or invalid origin fails closed instead of falling back.
func kubernetesIdentity(op *execution.Operation) (KubernetesIdentity, error) {
	if op == nil || !op.Origin.Valid() {
		return "", errors.New("held operation has no valid origin")
	}
	if op.Origin.Kind == execution.OriginRecipe {
		return KubernetesRecipeIdentity, nil
	}
	return KubernetesTemplateIdentity, nil
}

// unsavedEnvironmentNamespace returns the namespace UCP approved for the template identity's
// Kubernetes extension resources when the record's own deployment writes its one environment,
// so the engine can deploy them before that write is saved, as it does in Off. Preflight
// approved the namespace as the one that write names. It applies only when the record names
// exactly that environment, routes its write, and approved exactly one namespace; any other
// record, such as one whose environment was deleted, still needs the saved environment. The
// namespace has no recorded UID, so the template identity is bound there only if an
// administrator bound it, as a Radius.Core environment's namespace already requires.
func unsavedEnvironmentNamespace(identity KubernetesIdentity, record execution.Approval, environmentID string) (resolvedNamespace, bool) {
	if identity != KubernetesTemplateIdentity || len(record.KubernetesNamespaces) != 1 {
		return resolvedNamespace{}, false
	}
	environments := record.EnvironmentIDs()
	if len(environments) != 1 || !execution.SameID(environments[0], environmentID) {
		return resolvedNamespace{}, false
	}
	id, err := resources.ParseResource(environmentID)
	if err != nil || !isEnvironmentType(strings.ToLower(id.Type())) ||
		!execution.ContainsPair(record.Routes, strings.ToLower(id.Type())+"/write", environmentID) {
		return resolvedNamespace{}, false
	}
	return resolvedNamespace{name: record.KubernetesNamespaces[0]}, true
}

// resolvedNamespace is an environment's or application's resolved namespace and the UID
// Applications RP recorded when Radius created that namespace for it.
type resolvedNamespace struct{ name, uid string }

// environmentNamespace is the record environment's Kubernetes namespace and its
// recorded UID. A delete-only record whose environment was deleted is denied.
func (b *Broker) environmentNamespace(ctx context.Context, environmentID string) (resolvedNamespace, error) {
	providers, err := b.environmentProviders(ctx, environmentID)
	if err != nil {
		return resolvedNamespace{}, err
	}
	var namespace resolvedNamespace
	if compute := providers.Properties.Compute.Kubernetes; compute != nil {
		namespace = resolvedNamespace{name: compute.Namespace, uid: compute.NamespaceUID}
	}
	if provider := providers.Properties.Providers.Kubernetes; namespace.name == "" && provider != nil {
		namespace = resolvedNamespace{name: provider.Namespace, uid: provider.NamespaceUID}
	}
	if namespace.name == "" {
		return resolvedNamespace{}, errors.New("environment has no Kubernetes namespace")
	}
	if errs := validation.IsDNS1123Label(namespace.name); len(errs) > 0 {
		return resolvedNamespace{}, fmt.Errorf("environment Kubernetes namespace %q is invalid", namespace.name)
	}
	return namespace, nil
}

// applicationNamespace is the namespace the record's application deploys into:
// the <environment namespace>-<application> default or the application's
// kubernetesNamespace override, as its frontend resolved and admitted it. Its
// name is "" for an environment-scoped record, for an application ID that does not
// name an application resource, for an application that does not exist yet or
// has no resolved namespace, and when it is the environment
// namespace. An application of another environment is denied.
func (b *Broker) applicationNamespace(ctx context.Context, approval execution.Approval, environmentNamespace string) (resolvedNamespace, error) {
	if approval.Application == "" {
		return resolvedNamespace{}, nil
	}
	id, err := resources.ParseResource(approval.Application)
	if err != nil || !slices.Contains(applicationTypes, strings.ToLower(id.Type())) {
		return resolvedNamespace{}, nil
	}
	obj, err := b.database.Get(ctx, id.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return resolvedNamespace{}, nil
	}
	if err != nil {
		return resolvedNamespace{}, fmt.Errorf("%w: read application: %w", errScopeUnavailable, err)
	}
	raw, err := json.Marshal(obj.Data)
	if err != nil {
		return resolvedNamespace{}, fmt.Errorf("%w: encode application: %w", errScopeUnavailable, err)
	}
	var application struct {
		Properties struct {
			Environment string `json:"environment"`
			Status      struct {
				Compute struct {
					Kubernetes *struct {
						Namespace    string `json:"namespace"`
						NamespaceUID string `json:"namespaceUid"`
					} `json:"kubernetes"`
				} `json:"compute"`
			} `json:"status"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &application); err != nil {
		return resolvedNamespace{}, fmt.Errorf("decode application: %w", err)
	}
	compute := application.Properties.Status.Compute.Kubernetes
	if compute == nil || compute.Namespace == "" || compute.Namespace == environmentNamespace {
		return resolvedNamespace{}, nil
	}
	if !strings.EqualFold(application.Properties.Environment, approval.Environment) {
		return resolvedNamespace{}, errors.New("record application belongs to another environment")
	}
	if errs := validation.IsDNS1123Label(compute.Namespace); len(errs) > 0 {
		return resolvedNamespace{}, fmt.Errorf("application Kubernetes namespace %q is invalid", compute.Namespace)
	}
	return resolvedNamespace{name: compute.Namespace, uid: compute.NamespaceUID}, nil
}
