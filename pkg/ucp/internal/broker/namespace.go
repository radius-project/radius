// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	radiuskubernetes "github.com/radius-project/radius/pkg/kubernetes"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/resources"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// NamespaceComponent is the only component that may ensure namespaces: the
// Applications RP frontend, which validates and creates environment and
// application namespaces.
const NamespaceComponent = "applications-rp"

// namespaceClaims are the database fields through which an environment or an
// application claims a Kubernetes namespace.
var namespaceClaims = []struct{ resourceType, field string }{
	{"Applications.Core/environments", "properties.compute.kubernetes.namespace"},
	{"Radius.Core/environments", "properties.providers.kubernetes.namespace"},
	{"Applications.Core/applications", "properties.status.compute.kubernetes.namespace"},
}

// namespaceProvisioner ensures namespaces on the issuer's cluster.
type namespaceProvisioner interface {
	// provisionNamespace refuses namespaces the issuer protects, then gets, or
	// with create creates, name for owner and adds the missing labels. It
	// returns the live UID, or "" when name does not exist and create is
	// false, and whether Radius created name for owner.
	provisionNamespace(ctx context.Context, name, owner string, labels map[string]string, create bool) (string, bool, error)
	// templateBinding reads, without changing anything, whether namespace has a
	// RoleBinding granting ClusterRole radius-template to environment's template
	// service account. It returns that service account as <namespace>/<name>.
	templateBinding(ctx context.Context, namespace, environment string) (string, bool, error)
}

var (
	_ namespaceProvisioner = (*ControlPlaneIssuer)(nil)
	_ namespaceProvisioner = (*RemoteTarget)(nil)
)

func (i *ControlPlaneIssuer) provisionNamespace(ctx context.Context, name, owner string, labels map[string]string, create bool) (string, bool, error) {
	if err := protectedTemplateNamespace(name, i.templates.namespace); err != nil {
		return "", false, errNamespaceProtected(err)
	}
	if err := i.protectedNamespace(name); err != nil {
		return "", false, errNamespaceProtected(err)
	}
	return provisionNamespace(ctx, i.client, name, owner, labels, create)
}

func (r *RemoteTarget) provisionNamespace(ctx context.Context, name, owner string, labels map[string]string, create bool) (string, bool, error) {
	if err := protectedTemplateNamespace(name, r.identities.TemplateNamespace); err != nil {
		return "", false, errNamespaceProtected(err)
	}
	if name == r.identities.Namespace {
		return "", false, errNamespaceProtected(fmt.Errorf("namespace %s holds the remote target's recipe identity", name))
	}
	return provisionNamespace(ctx, r.tokens, name, owner, labels, create)
}

func (i *ControlPlaneIssuer) templateBinding(ctx context.Context, namespace, environment string) (string, bool, error) {
	return i.templates.hasBinding(ctx, namespace, environment)
}

func (r *RemoteTarget) templateBinding(ctx context.Context, namespace, environment string) (string, bool, error) {
	return r.templates.hasBinding(ctx, namespace, environment)
}

// errProtectedNamespace marks a namespace Radius never provisions for an environment.
var errProtectedNamespace = errors.New("namespace is protected")

func errNamespaceProtected(err error) error { return fmt.Errorf("%w: %w", errProtectedNamespace, err) }

// NamespaceOwnerAnnotation records, on a namespace Radius created, the lowercased
// environment or application it was created for. A later ensure for the same
// owner reports the namespace as created, so Applications RP still records it as
// owned when the request that created it failed before the owner was saved.
const NamespaceOwnerAnnotation = radiuskubernetes.AnnotationCreatedFor

func provisionNamespace(ctx context.Context, client kubernetes.Interface, name, owner string, labels map[string]string, create bool) (string, bool, error) {
	namespaces := client.CoreV1().Namespaces()
	owner = strings.ToLower(owner)
	if create {
		created, err := namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: name, Labels: labels, Annotations: map[string]string{NamespaceOwnerAnnotation: owner},
		}}, metav1.CreateOptions{})
		if err == nil {
			if created.UID == "" {
				return "", false, fmt.Errorf("create namespace %s: API server returned no UID", name)
			}
			return string(created.UID), true, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return "", false, fmt.Errorf("create namespace %s: %w", name, err)
		}
	}
	var uid string
	var owned bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, err := namespaces.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		uid = string(live.UID)
		owned = owner != "" && live.Annotations[NamespaceOwnerAnnotation] == owner
		missing := authz.MissingLabels(live.Labels, labels)
		if len(missing) == 0 {
			return nil
		}
		if live.Labels == nil {
			live.Labels = map[string]string{}
		}
		maps.Copy(live.Labels, missing)
		_, err = namespaces.Update(ctx, live, metav1.UpdateOptions{})
		return err
	})
	if apierrors.IsNotFound(err) && !create {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("ensure namespace %s: %w", name, err)
	}
	return uid, owned, nil
}

// EnsureKubernetesNamespace gets, or with request.Create creates, an environment or
// application namespace on the deployment target and adds its missing Pod Security
// labels, or with request.ResolveDefault only returns the target's default
// namespace. Only NamespaceComponent may call it. It refuses the control-plane
// namespace on the control-plane cluster, reserved and identity namespaces, a
// namespace another environment or another environment's application claims, and
// an application of another environment. It does not bind the template identity:
// that happens when a token is issued, and only when the namespace UID that
// Applications RP records matches the live namespace.
func (b *Broker) EnsureKubernetesNamespace(ctx context.Context, request credentialbroker.KubernetesNamespaceRequest) (*credentialbroker.KubernetesNamespace, error) {
	denied := func(code string, err error) error {
		return denial("POST", credentialbroker.KubernetesNamespacePath, code, err)
	}
	component, verified := b.identity.VerifiedComponent(ctx)
	if !verified {
		return nil, denied(v1.CodeInvalidAuthenticationInfo, errors.New("caller is not a verified component"))
	}
	// The identity has already checked the Radius namespace of the canonical
	// <component>.<namespace>.svc name.
	if name, _, _ := strings.Cut(component, "."); name != NamespaceComponent {
		return nil, denied(v1.CodeAuthorizationFailed, fmt.Errorf("component %q may not ensure namespaces", component))
	}
	provisioner, ok := b.namespaceProvisioner()
	if !ok {
		return nil, denied(v1.CodeAuthorizationUnavailable, errors.New("kubernetes namespace provisioning is not configured"))
	}
	if request.ResolveDefault {
		if request.Namespace != "" {
			return nil, denied(v1.CodeAuthorizationFailed, errors.New("a default namespace request names no namespace"))
		}
		return &credentialbroker.KubernetesNamespace{Namespace: b.defaultNamespace()}, nil
	}
	if errs := validation.IsDNS1123Label(request.Namespace); len(errs) > 0 {
		return nil, denied(v1.CodeAuthorizationFailed, fmt.Errorf("namespace %q is invalid", request.Namespace))
	}
	level, err := authz.ParsePodSecurityLevel(request.PodSecurityLevel)
	if err != nil {
		return nil, denied(v1.CodeAuthorizationFailed, err)
	}
	if err := b.checkNamespaceClaim(ctx, request); err != nil {
		if errors.Is(err, errScopeUnavailable) {
			return nil, denied(v1.CodeAuthorizationUnavailable, err)
		}
		return nil, denied(v1.CodeAuthorizationFailed, err)
	}

	opts, err := b.identifyTarget(ctx)
	if err != nil {
		return nil, b.targetNotReady("POST", credentialbroker.KubernetesNamespacePath, err)
	}
	if b.remoteTarget != nil && !opts.TargetClusterIsDistinct {
		return nil, denied(v1.CodeAuthorizationFailed, errTargetIsControlPlane)
	}
	if b.remoteTarget != nil {
		if err := b.remoteTarget.ready(ctx, distinctProven); err != nil {
			return nil, b.targetNotReady("POST", credentialbroker.KubernetesNamespacePath, err)
		}
	}
	if opts.IsControlPlaneNamespace(request.Namespace) {
		return nil, denied(v1.CodeAdmissionPolicyDenied, errors.New("namespace is the control-plane namespace"))
	}
	opts.PodSecurityLevel = level
	owner := cmp.Or(request.Application, request.Environment)
	provision := func(labels map[string]string, create bool) (string, bool, error) {
		uid, created, err := provisioner.provisionNamespace(ctx, request.Namespace, owner, labels, create)
		if errors.Is(err, errProtectedNamespace) {
			return "", false, denied(v1.CodeAdmissionPolicyDenied, err)
		}
		if b.remoteTarget != nil && apierrors.IsForbidden(err) {
			b.remoteTarget.invalidate()
			return "", false, denied(v1.CodeTargetClusterNotReady, issuanceNotReady("", "", err))
		}
		return uid, created, err
	}
	ensured := &credentialbroker.KubernetesNamespace{}
	// A namespace Radius created for the environment is bound when a token is
	// issued; any other namespace must already be bound by an administrator.
	// The binding is read before any label is written, so a rejected request
	// leaves an existing namespace unchanged.
	checkBinding := func(uid string, created bool) (bool, error) {
		if !request.RequireTemplateBinding || request.Application != "" || uid == "" || created || ensured.TemplateServiceAccount != "" {
			return true, nil
		}
		serviceAccount, bound, err := provisioner.templateBinding(ctx, request.Namespace, request.Environment)
		if err != nil {
			return false, denied(v1.CodeAuthorizationUnavailable, err)
		}
		ensured.TemplateServiceAccount, ensured.TemplateUnbound = serviceAccount, !bound
		return bound, nil
	}
	if request.RequireTemplateBinding && request.Application == "" {
		uid, created, err := provision(nil, false)
		if err != nil {
			return nil, err
		}
		if uid == "" && !request.Create {
			return ensured, nil
		}
		if bound, err := checkBinding(uid, created); err != nil {
			return nil, err
		} else if !bound {
			ensured.UID = uid
			return ensured, nil
		}
	}
	uid, created, err := provision(opts.PodSecurityLabels(request.Namespace), request.Create)
	if err != nil {
		return nil, err
	}
	ensured.UID, ensured.Created = uid, created
	// A namespace that appeared between the read and a create is checked here.
	if _, err := checkBinding(uid, created); err != nil {
		return nil, err
	}
	return ensured, nil
}

// defaultNamespace is the deployment target's default namespace: the one the
// remote target's kubeconfig context pins, or "default".
func (b *Broker) defaultNamespace() string {
	if b.remoteTarget != nil && b.remoteTarget.defaultNamespace != "" {
		return b.remoteTarget.defaultNamespace
	}
	return "default"
}

func (b *Broker) namespaceProvisioner() (namespaceProvisioner, bool) {
	if b.remoteTarget != nil {
		return b.remoteTarget, true
	}
	if b.controlPlane == nil {
		return nil, false
	}
	provisioner, ok := b.controlPlane.(namespaceProvisioner)
	return provisioner, ok
}

// checkNamespaceClaim requires request's application, when named, to belong to
// request's environment, and the namespace to be unclaimed by every other
// environment and by applications of every other environment in the plane. The
// environment itself may not exist yet, because an environment's namespace is
// ensured before the environment is saved.
func (b *Broker) checkNamespaceClaim(ctx context.Context, request credentialbroker.KubernetesNamespaceRequest) error {
	environment, err := resources.ParseResource(request.Environment)
	if err != nil || !isEnvironmentType(strings.ToLower(environment.Type())) {
		return errors.New("environment is not an environment resource")
	}
	if request.Application != "" {
		application, err := resources.ParseResource(request.Application)
		if err != nil || !slices.Contains(applicationTypes, strings.ToLower(application.Type())) {
			return errors.New("application is not an application resource")
		}
		if _, err := b.environmentProviders(ctx, request.Environment); err != nil {
			return err
		}
		obj, err := b.database.Get(ctx, application.String())
		if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
			return fmt.Errorf("%w: read application: %w", errScopeUnavailable, err)
		}
		if err == nil {
			if owner, err := claimEnvironment(obj); err != nil {
				return err
			} else if !strings.EqualFold(owner, request.Environment) {
				return errors.New("application belongs to another environment")
			}
		}
	}

	for _, claim := range namespaceClaims {
		result, err := b.database.Query(ctx, database.Query{
			RootScope: environment.PlaneScope(), ScopeRecursive: true, ResourceType: claim.resourceType,
			Filters: []database.QueryFilter{{Field: claim.field, Value: request.Namespace}},
		})
		if err != nil {
			return fmt.Errorf("%w: query namespace claims: %w", errScopeUnavailable, err)
		}
		for _, item := range result.Items {
			owner := item.ID
			if !isEnvironmentType(strings.ToLower(claim.resourceType)) {
				if owner, err = claimEnvironment(&item); err != nil {
					return err
				}
			}
			if !strings.EqualFold(owner, request.Environment) {
				return fmt.Errorf("namespace %s is claimed by another environment", request.Namespace)
			}
		}
	}
	return nil
}

// claimEnvironment is the environment of an application resource.
func claimEnvironment(obj *database.Object) (string, error) {
	raw, err := json.Marshal(obj.Data)
	if err != nil {
		return "", fmt.Errorf("%w: encode application: %w", errScopeUnavailable, err)
	}
	var application struct {
		Properties struct {
			Environment string `json:"environment"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &application); err != nil {
		return "", fmt.Errorf("decode application: %w", err)
	}
	return application.Properties.Environment, nil
}
