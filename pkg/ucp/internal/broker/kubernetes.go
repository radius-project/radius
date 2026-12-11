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
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// Namespace is the environment namespace the token is for.
	Namespace string
	// ApplicationNamespace is the resolved namespace of the record's
	// application when it differs from Namespace, and only for the template
	// identity. Templates deploy the application's resources there.
	ApplicationNamespace string
	Duration             time.Duration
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
// cluster operator provisions them in Namespace and binds each one's RBAC on
// the target, including RoleBinding radius-template in each environment and
// application namespace; the broker only requests their tokens and never
// creates RBAC.
type TargetIdentities struct {
	Namespace              string
	TemplateServiceAccount string
	RecipeServiceAccount   string
}

// RemoteTarget issues tokens on the remote target cluster. It is the only
// holder of the target kubeconfig: tokens use its address and CA, never its
// credential. That credential should be able only to create tokens for the two
// identities and get the kube-system namespace.
type RemoteTarget struct {
	tokens       kubernetes.Interface
	controlPlane runtime_client.Client
	target       runtime_client.Client
	endpoint     credentialbroker.KubernetesEndpoint
	identities   TargetIdentities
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
	return NewRemoteTarget(config, controlPlane, identities)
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
	return newRemoteTarget(tokens, controlPlane, target, endpoint, identities)
}

func newRemoteTarget(tokens kubernetes.Interface, controlPlane, target runtime_client.Client,
	endpoint credentialbroker.KubernetesEndpoint, identities TargetIdentities) (*RemoteTarget, error) {
	if tokens == nil || controlPlane == nil || target == nil {
		return nil, errors.New("remote target requires control-plane and target clients")
	}
	if errs := validation.IsDNS1123Label(identities.Namespace); len(errs) > 0 {
		return nil, fmt.Errorf("remote target identity namespace %q is invalid", identities.Namespace)
	}
	for _, name := range []string{identities.TemplateServiceAccount, identities.RecipeServiceAccount} {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			return nil, fmt.Errorf("remote target service account %q is invalid", name)
		}
	}
	if identities.TemplateServiceAccount == identities.RecipeServiceAccount {
		return nil, errors.New("remote target template and recipe identities must differ")
	}
	return &RemoteTarget{tokens: tokens, controlPlane: controlPlane, target: target, endpoint: endpoint, identities: identities}, nil
}

// authorize is the default TargetAuthorizationFunc. Without a remote target it
// passes no clients, so a mounted target kubeconfig fails closed.
func (r *RemoteTarget) authorize(ctx context.Context, opts authz.Options, namespace string) (authz.Options, error) {
	if r == nil {
		return kubeutil.DeploymentTargetAuthorization(ctx, opts, nil, nil, namespace)
	}
	return kubeutil.DeploymentTargetAuthorization(ctx, opts, r.controlPlane, r.target, namespace)
}

// IssueKubernetes requests a token for the identity's service account for the
// target API server's default audience. The token's permissions are that
// identity's RBAC on the target.
func (r *RemoteTarget) IssueKubernetes(ctx context.Context, request KubernetesIssueRequest) (KubernetesIssuedToken, error) {
	var name string
	switch request.Identity {
	case KubernetesTemplateIdentity:
		name = r.identities.TemplateServiceAccount
	case KubernetesRecipeIdentity:
		name = r.identities.RecipeServiceAccount
	default:
		return KubernetesIssuedToken{}, fmt.Errorf("unknown Kubernetes identity %q", request.Identity)
	}
	seconds := int64(request.Duration / time.Second)
	issued, err := r.tokens.CoreV1().ServiceAccounts(r.identities.Namespace).CreateToken(ctx, name,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}, metav1.CreateOptions{})
	if err != nil {
		return KubernetesIssuedToken{}, remoteTokenError(r.identities.Namespace, name, err)
	}
	return KubernetesIssuedToken{
		Token: issued.Status.Token, ExpirationTimestamp: issued.Status.ExpirationTimestamp.Time,
		ServiceAccount: "system:serviceaccount:" + r.identities.Namespace + ":" + name,
		Namespace:      request.Namespace, Endpoint: r.endpoint,
	}, nil
}

// remoteTokenError names the target service account and, for the common
// misconfigurations, the prerequisite the operator must provision on the target.
// UCP logs it; the broker's caller receives only a generic failure.
func remoteTokenError(namespace, name string, err error) error {
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("service account %s/%s does not exist on the remote target; create it before deploying: %w", namespace, name, err)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("the target kubeconfig needs \"create\" on \"serviceaccounts/token\" for %s in namespace %s: %w", name, namespace, err)
	default:
		return fmt.Errorf("request token for service account %s/%s on the remote target: %w", namespace, name, err)
	}
}

// KubernetesToken issues a service account token for the current holder's
// deployment identity: the recipe identity when the held operation's origin is
// a recipe, otherwise the template identity. The token is never for the control-plane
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
	namespace, err := b.environmentNamespace(ctx, read.Record.Approval.Environment)
	if err != nil {
		return nil, denyScope(work, err)
	}
	applicationNamespace := ""
	if identity == KubernetesTemplateIdentity {
		if applicationNamespace, err = b.applicationNamespace(ctx, read.Record.Approval, namespace); err != nil {
			return nil, denyScope(work, err)
		}
	}

	// Compare cluster identities for the control-plane namespace so that the
	// comparison always runs when a target kubeconfig is configured.
	opts, err := b.targetAuthorization(ctx, b.authz, b.authz.EffectiveControlPlaneNamespace())
	if err != nil {
		return nil, deny(work, v1.CodeAuthorizationUnavailable, fmt.Errorf("identify deployment target: %w", err))
	}
	issuer := b.controlPlane
	if b.remoteTarget != nil {
		if !opts.TargetClusterIsDistinct {
			return nil, deny(work, v1.CodeCredentialIssuanceDenied, errors.New("remote target is the control-plane cluster"))
		}
		issuer = b.remoteTarget
	}
	if opts.IsControlPlaneNamespace(namespace) {
		return nil, deny(work, v1.CodeCredentialIssuanceDenied, errors.New("environment namespace is the control-plane namespace"))
	}
	if applicationNamespace != "" && opts.IsControlPlaneNamespace(applicationNamespace) {
		return nil, deny(work, v1.CodeCredentialIssuanceDenied, errors.New("application namespace is the control-plane namespace"))
	}

	issued, err := issuer.IssueKubernetes(ctx, KubernetesIssueRequest{
		Identity: identity, Namespace: namespace, ApplicationNamespace: applicationNamespace,
		Duration: b.tokenDuration(read.Record.ExpiresAt, b.maxKubernetesDuration, minKubernetesDuration),
	})
	if err != nil {
		return nil, fmt.Errorf("issue Kubernetes token: %w", err)
	}
	if issued.Token == "" || issued.ExpirationTimestamp.IsZero() || issued.ServiceAccount == "" {
		return nil, errors.New("kubernetes issuer returned an incomplete token")
	}
	return &credentialbroker.KubernetesToken{
		Token: issued.Token, ExpirationTimestamp: issued.ExpirationTimestamp, Endpoint: issued.Endpoint,
		Namespace: namespace, ServiceAccount: issued.ServiceAccount,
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

// environmentNamespace is the record environment's Kubernetes namespace. A
// delete-only record whose environment was deleted is denied.
func (b *Broker) environmentNamespace(ctx context.Context, environmentID string) (string, error) {
	providers, err := b.environmentProviders(ctx, environmentID)
	if err != nil {
		return "", err
	}
	namespace := ""
	if compute := providers.Properties.Compute.Kubernetes; compute != nil {
		namespace = compute.Namespace
	}
	if provider := providers.Properties.Providers.Kubernetes; namespace == "" && provider != nil {
		namespace = provider.Namespace
	}
	if namespace == "" {
		return "", errors.New("environment has no Kubernetes namespace")
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return "", fmt.Errorf("environment Kubernetes namespace %q is invalid", namespace)
	}
	return namespace, nil
}

var applicationTypes = []string{"applications.core/applications", "radius.core/applications"}

// applicationNamespace is the namespace the record's application deploys into:
// the <environment namespace>-<application> default or the application's
// kubernetesNamespace override, as its frontend resolved and admitted it. It
// is "" for an environment-scoped record, for an application ID that does not
// name an application resource, for an application that does not exist yet or
// has no resolved namespace, and when it is the environment
// namespace. An application of another environment is denied.
func (b *Broker) applicationNamespace(ctx context.Context, approval execution.Approval, environmentNamespace string) (string, error) {
	if approval.Application == "" {
		return "", nil
	}
	id, err := resources.ParseResource(approval.Application)
	if err != nil || !slices.Contains(applicationTypes, strings.ToLower(id.Type())) {
		return "", nil
	}
	obj, err := b.database.Get(ctx, id.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: read application: %w", errScopeUnavailable, err)
	}
	raw, err := json.Marshal(obj.Data)
	if err != nil {
		return "", fmt.Errorf("%w: encode application: %w", errScopeUnavailable, err)
	}
	var application struct {
		Properties struct {
			Environment string `json:"environment"`
			Status      struct {
				Compute struct {
					Kubernetes *struct {
						Namespace string `json:"namespace"`
					} `json:"kubernetes"`
				} `json:"compute"`
			} `json:"status"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &application); err != nil {
		return "", fmt.Errorf("decode application: %w", err)
	}
	compute := application.Properties.Status.Compute.Kubernetes
	if compute == nil || compute.Namespace == "" || compute.Namespace == environmentNamespace {
		return "", nil
	}
	if !strings.EqualFold(application.Properties.Environment, approval.Environment) {
		return "", errors.New("record application belongs to another environment")
	}
	if errs := validation.IsDNS1123Label(compute.Namespace); len(errs) > 0 {
		return "", fmt.Errorf("application Kubernetes namespace %q is invalid", compute.Namespace)
	}
	return compute.Namespace, nil
}
