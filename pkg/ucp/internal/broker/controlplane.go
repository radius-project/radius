// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Names of the deployment identities the Helm chart creates in the namespace
// Radius is installed in (deploy/Chart/templates/global/deployment-identities.yaml).
const (
	// TemplateServiceAccount deploys application templates. Its only grant is
	// TemplateClusterRole through a TemplateRoleBinding in each environment and
	// application namespace, so it cannot change cluster-scoped objects such as ClusterRoles,
	// namespace labels or admission policies.
	TemplateServiceAccount = "radius-template"
	// TemplateClusterRole is the ClusterRole the template identity holds inside
	// an environment or application namespace. It is never bound cluster-wide.
	TemplateClusterRole = "radius-template"
	// TemplateRoleBinding is the RoleBinding the issuer keeps in each environment
	// and application namespace it issues template tokens for.
	TemplateRoleBinding = "radius-template"
	// RecipeServiceAccount deploys approved recipes. The chart binds it to
	// global.rbac.identities.recipeClusterRole, cluster-admin by default.
	RecipeServiceAccount = "radius-recipe"
)

// ControlPlaneIssuer issues TokenRequest tokens for the template and recipe
// identities in the cluster Radius runs in. An issued token stays valid until
// it expires, even if the deployment record is revoked first.
type ControlPlaneIssuer struct {
	client    kubernetes.Interface
	namespace string
}

var _ KubernetesIssuer = (*ControlPlaneIssuer)(nil)

// NewControlPlaneIssuer returns an issuer that uses client, UCP's own in-cluster
// identity, for service accounts in namespace, the namespace Radius is installed in.
func NewControlPlaneIssuer(client kubernetes.Interface, namespace string) (*ControlPlaneIssuer, error) {
	if client == nil {
		return nil, errors.New("the control-plane Kubernetes issuer requires a client")
	}
	if namespace == "" {
		return nil, errors.New("the control-plane Kubernetes issuer requires the Radius namespace")
	}
	return &ControlPlaneIssuer{client: client, namespace: namespace}, nil
}

// IssueKubernetes returns a token for request's identity. For the template
// identity it first makes sure the RoleBinding in the environment namespace,
// and in the application namespace when there is one, grants exactly
// TemplateClusterRole to the template service account.
func (i *ControlPlaneIssuer) IssueKubernetes(ctx context.Context, request KubernetesIssueRequest) (KubernetesIssuedToken, error) {
	if request.Duration < minKubernetesDuration {
		return KubernetesIssuedToken{}, fmt.Errorf("Kubernetes token lifetime %s is below the %s minimum", request.Duration, minKubernetesDuration)
	}
	var serviceAccount string
	switch request.Identity {
	case KubernetesTemplateIdentity:
		namespaces := []string{request.Namespace}
		if request.ApplicationNamespace != "" && request.ApplicationNamespace != request.Namespace {
			namespaces = append(namespaces, request.ApplicationNamespace)
		}
		for _, namespace := range namespaces {
			if err := i.protectedNamespace(namespace); err != nil {
				return KubernetesIssuedToken{}, err
			}
		}
		for _, namespace := range namespaces {
			if err := i.ensureTemplateBinding(ctx, namespace); err != nil {
				return KubernetesIssuedToken{}, err
			}
		}
		serviceAccount = TemplateServiceAccount
	case KubernetesRecipeIdentity:
		serviceAccount = RecipeServiceAccount
	default:
		return KubernetesIssuedToken{}, fmt.Errorf("unknown Kubernetes deployment identity %q", request.Identity)
	}

	seconds := int64(request.Duration / time.Second)
	response, err := i.client.CoreV1().ServiceAccounts(i.namespace).CreateToken(ctx, serviceAccount, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds},
	}, metav1.CreateOptions{})
	if err != nil {
		return KubernetesIssuedToken{}, fmt.Errorf("request a token for service account %s/%s: %w", i.namespace, serviceAccount, err)
	}
	if response.Status.Token == "" || response.Status.ExpirationTimestamp.IsZero() {
		return KubernetesIssuedToken{}, fmt.Errorf("the token request for service account %s/%s returned no token", i.namespace, serviceAccount)
	}
	return KubernetesIssuedToken{
		Token:               response.Status.Token,
		ExpirationTimestamp: response.Status.ExpirationTimestamp.Time,
		ServiceAccount:      fmt.Sprintf("system:serviceaccount:%s:%s", i.namespace, serviceAccount),
		Namespace:           request.Namespace,
	}, nil
}

// protectedNamespace refuses namespaces the template identity must never
// administer: the Radius namespace and Kubernetes' reserved kube- namespaces,
// where namespace admin rights reach cluster-wide credentials.
func (i *ControlPlaneIssuer) protectedNamespace(namespace string) error {
	switch {
	case namespace == "":
		return errors.New("the template identity requires an environment namespace")
	case namespace == i.namespace:
		return fmt.Errorf("the template identity cannot deploy into the Radius namespace %s", namespace)
	case strings.HasPrefix(namespace, "kube-"):
		return fmt.Errorf("the template identity cannot deploy into the reserved namespace %s", namespace)
	}
	return nil
}

// templateBindingAttempts bounds how often ensureTemplateBinding re-reads the
// binding after losing a create or update race with a concurrent request.
const templateBindingAttempts = 5

// ensureTemplateBinding makes namespace's TemplateRoleBinding
// grant exactly TemplateClusterRole to the template service account. Concurrent
// requests for one namespace can race to create or repair it; the loser re-reads
// and re-validates the binding rather than failing.
func (i *ControlPlaneIssuer) ensureTemplateBinding(ctx context.Context, namespace string) error {
	var err error
	for range templateBindingAttempts {
		err = i.reconcileTemplateBinding(ctx, namespace)
		if !apierrors.IsAlreadyExists(err) && !apierrors.IsConflict(err) {
			return err
		}
	}
	return err
}

func (i *ControlPlaneIssuer) reconcileTemplateBinding(ctx context.Context, namespace string) error {
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}
	subjects := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccount, Namespace: i.namespace}}
	bindings := i.client.RbacV1().RoleBindings(namespace)

	existing, err := bindings.Get(ctx, TemplateRoleBinding, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = bindings.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: namespace, Labels: map[string]string{
				"app.kubernetes.io/name": TemplateRoleBinding, "app.kubernetes.io/part-of": "radius",
				"app.kubernetes.io/managed-by": "ucp",
			}},
			RoleRef: roleRef, Subjects: subjects,
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("bind the template identity in namespace %s: %w", namespace, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the template identity binding in namespace %s: %w", namespace, err)
	}
	// The role reference is immutable; a binding to any other role is not ours.
	if existing.RoleRef != roleRef {
		return fmt.Errorf("RoleBinding %s/%s grants %s %s, not ClusterRole %s", namespace, TemplateRoleBinding,
			existing.RoleRef.Kind, existing.RoleRef.Name, TemplateClusterRole)
	}
	if slices.Equal(existing.Subjects, subjects) {
		return nil
	}
	existing.Subjects = subjects
	if _, err := bindings.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("repair the template identity binding in namespace %s: %w", namespace, err)
	}
	return nil
}
