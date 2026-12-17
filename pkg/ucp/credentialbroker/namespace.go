// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credentialbroker

import (
	"context"
	"errors"
)

// KubernetesNamespacePath ensures an environment or application namespace on the
// deployment target. Only Applications RP may call it, in enforce, because
// enforce does not give its frontend a target kubeconfig.
const KubernetesNamespacePath = "/internal/credentials/kubernetes/namespace"

// KubernetesNamespaceRequest is the body of a request to KubernetesNamespacePath.
type KubernetesNamespaceRequest struct {
	// Environment is the environment that claims Namespace.
	Environment string `json:"environment"`
	// Application is the application that claims Namespace, or empty for the
	// environment's own namespace.
	Application string `json:"application,omitempty"`
	// Namespace is the Kubernetes namespace to ensure.
	Namespace string `json:"namespace"`
	// Create creates Namespace when it does not exist. Otherwise a missing
	// namespace is reported with an empty UID.
	Create bool `json:"create,omitempty"`
	// ResolveDefault asks only for the deployment target's default namespace,
	// returned in KubernetesNamespace.Namespace: the namespace pinned by the
	// target kubeconfig's current context, or "default". Namespace must be
	// empty, and nothing is checked or changed on the target.
	ResolveDefault bool `json:"resolveDefault,omitempty"`
	// PodSecurityLevel selects the Pod Security labels the broker adds, without
	// changing labels already set.
	PodSecurityLevel string `json:"podSecurityLevel,omitempty"`
	// RequireTemplateBinding asks the broker to report whether an existing
	// namespace that Radius did not create for the environment has a RoleBinding
	// that grants ClusterRole radius-template to the environment's template
	// service account. The broker only reads the bindings and never creates one.
	RequireTemplateBinding bool `json:"requireTemplateBinding,omitempty"`
}

// KubernetesNamespace is the ensured namespace on the deployment target.
type KubernetesNamespace struct {
	// Namespace is the deployment target's default namespace when the request
	// set ResolveDefault, and empty otherwise.
	Namespace string `json:"namespace,omitempty"`
	// UID is the live namespace's UID, or empty when it does not exist and
	// Create was false.
	UID string `json:"uid,omitempty"`
	// Created reports whether Radius created the namespace for the request's
	// application, or for its environment when it names none: by this request,
	// or by an earlier one whose owner was not saved.
	Created bool `json:"created,omitempty"`
	// TemplateServiceAccount is the environment's template service account, as
	// <namespace>/<name>, when the request set RequireTemplateBinding.
	TemplateServiceAccount string `json:"templateServiceAccount,omitempty"`
	// TemplateUnbound reports that the request set RequireTemplateBinding and the
	// existing namespace has no RoleBinding that grants ClusterRole
	// radius-template to TemplateServiceAccount.
	TemplateUnbound bool `json:"templateUnbound,omitempty"`
}

// KubernetesNamespaceEnsurer ensures namespaces on the deployment target.
type KubernetesNamespaceEnsurer interface {
	EnsureKubernetesNamespace(ctx context.Context, request KubernetesNamespaceRequest) (*KubernetesNamespace, error)
}

var _ KubernetesNamespaceEnsurer = (*Client)(nil)

// EnsureKubernetesNamespace asks the broker to ensure request's namespace.
func (c *Client) EnsureKubernetesNamespace(ctx context.Context, request KubernetesNamespaceRequest) (*KubernetesNamespace, error) {
	var namespace KubernetesNamespace
	if err := c.post(ctx, KubernetesNamespacePath, request, &namespace); err != nil {
		return nil, err
	}
	if request.ResolveDefault {
		if namespace.Namespace == "" {
			return nil, errors.New("credential broker returned no default namespace")
		}
		return &namespace, nil
	}
	if namespace.UID == "" && (request.Create || namespace.Created) {
		return nil, errors.New("credential broker returned no namespace UID")
	}
	return &namespace, nil
}
