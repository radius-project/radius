// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// ControlPlaneIssuer issues TokenRequest tokens for the deployment identities in
// the cluster Radius runs in. The recipe identity is the chart's shared
// RecipeServiceAccount in the Radius namespace. The template identity is one
// service account per environment in the template namespace, which the chart
// creates; its only grant is TemplateClusterRole through a TemplateRoleBinding
// in the environment namespace and in application namespaces Radius created
// for that environment. An issued token stays valid until it expires, even if
// the deployment record is revoked first.
type ControlPlaneIssuer struct {
	client    kubernetes.Interface
	namespace string
	templates templateIdentities
}

var _ KubernetesIssuer = (*ControlPlaneIssuer)(nil)

// NewControlPlaneIssuer returns an issuer that uses client, UCP's own in-cluster
// identity, for the recipe service account in namespace, the namespace Radius is
// installed in, and for template service accounts in templateNamespace. config is
// client's configuration; the issuer reaches the same API server with an issued
// template token to check that token's access.
func NewControlPlaneIssuer(client kubernetes.Interface, config *rest.Config, namespace, templateNamespace string) (*ControlPlaneIssuer, error) {
	if client == nil || config == nil {
		return nil, errors.New("the control-plane Kubernetes issuer requires a client and its configuration")
	}
	if namespace == "" || templateNamespace == "" {
		return nil, errors.New("the control-plane Kubernetes issuer requires the Radius and template namespaces")
	}
	if namespace == templateNamespace {
		return nil, errors.New("the template namespace must not be the Radius namespace")
	}
	return &ControlPlaneIssuer{
		client: client, namespace: namespace,
		templates: templateIdentities{client: client, namespace: templateNamespace, tokenClient: tokenClientFor(config)},
	}, nil
}

// IssueKubernetes returns a token for request's identity. For the template
// identity it first readies the environment's service account and bindings, and
// returns the token once the API server enforces those bindings; see awaitAccess.
func (i *ControlPlaneIssuer) IssueKubernetes(ctx context.Context, request KubernetesIssueRequest) (KubernetesIssuedToken, error) {
	if request.Duration < minKubernetesDuration {
		return KubernetesIssuedToken{}, fmt.Errorf("Kubernetes token lifetime %s is below the %s minimum", request.Duration, minKubernetesDuration)
	}
	namespace, serviceAccount := i.namespace, RecipeServiceAccount
	var bound []string
	switch request.Identity {
	case KubernetesTemplateIdentity:
		var err error
		namespace = i.templates.namespace
		serviceAccount, bound, err = i.templates.prepare(ctx, request, i.protectedNamespace)
		if err != nil {
			return KubernetesIssuedToken{}, err
		}
	case KubernetesRecipeIdentity:
	default:
		return KubernetesIssuedToken{}, fmt.Errorf("unknown Kubernetes deployment identity %q", request.Identity)
	}

	response, err := requestToken(ctx, i.client, namespace, serviceAccount, request.Duration)
	if err != nil {
		return KubernetesIssuedToken{}, fmt.Errorf("request a token for service account %s/%s: %w", namespace, serviceAccount, err)
	}
	if response.Status.Token == "" || response.Status.ExpirationTimestamp.IsZero() {
		return KubernetesIssuedToken{}, fmt.Errorf("the token request for service account %s/%s returned no token", namespace, serviceAccount)
	}
	if err := i.templates.awaitAccess(ctx, response.Status.Token, bound); err != nil {
		return KubernetesIssuedToken{}, err
	}
	return KubernetesIssuedToken{
		Token:               response.Status.Token,
		ExpirationTimestamp: response.Status.ExpirationTimestamp.Time,
		ServiceAccount:      fmt.Sprintf("system:serviceaccount:%s:%s", namespace, serviceAccount),
		Namespace:           request.Namespace,
	}, nil
}

// protectedNamespace refuses the Radius namespace, which the template identity must never administer.
func (i *ControlPlaneIssuer) protectedNamespace(namespace string) error {
	if namespace == i.namespace {
		return fmt.Errorf("the template identity cannot deploy into the Radius namespace %s", namespace)
	}
	return nil
}

// sweepTemplateIdentities removes the template identities of deleted environments.
func (i *ControlPlaneIssuer) sweepTemplateIdentities(ctx context.Context, exists EnvironmentExistsFunc) error {
	return i.templates.sweep(ctx, exists)
}
