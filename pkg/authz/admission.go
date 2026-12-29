/*
Copyright 2026 The Radius Authors.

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

package authz

import (
	"context"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
)

// Admission rule identifiers. They match the rule names in the chart's
// radius-control-plane-isolation admission policy.
const (
	// RuleControlPlaneNamespace rejects environments, applications and workloads in the
	// Radius control-plane namespace.
	RuleControlPlaneNamespace = "control-plane-namespace"

	// RuleControlPlaneSecret rejects workloads and Applications.Core/secretStores that reference
	// a Radius control-plane Secret.
	RuleControlPlaneSecret = "control-plane-secret"

	// RuleSystemNamespace rejects environments, applications, Applications.Core/secretStores
	// Secret references and workloads in a Kubernetes system namespace (kube-system, kube-public or
	// kube-node-lease) on any cluster.
	RuleSystemNamespace = "system-namespace"
)

// EffectiveControlPlaneNamespace returns the configured control-plane namespace, or
// "radius-system" when it is unset.
func (o Options) EffectiveControlPlaneNamespace() string {
	if o.ControlPlaneNamespace == "" {
		return defaultControlPlaneNamespace
	}

	return o.ControlPlaneNamespace
}

// IsControlPlaneNamespace reports whether namespace is the Radius control-plane namespace
// on the cluster these options apply to.
func (o Options) IsControlPlaneNamespace(namespace string) bool {
	return !o.TargetClusterIsDistinct && strings.EqualFold(namespace, o.EffectiveControlPlaneNamespace())
}

// IsSystemNamespace reports whether namespace is a Kubernetes system namespace. Every cluster has
// them, so a distinct deployment target does not exempt them.
func IsSystemNamespace(namespace string) bool {
	return protectedNamespaces[strings.ToLower(namespace)]
}

// IsReservedNamespace reports whether the admission rules reject namespace: the control-plane
// namespace on this cluster or a Kubernetes system namespace.
func (o Options) IsReservedNamespace(namespace string) bool {
	return o.IsControlPlaneNamespace(namespace) || IsSystemNamespace(namespace)
}

// namespaceRule returns the admission rule namespace violates, or "" if it is allowed.
func (o Options) namespaceRule(namespace string) string {
	switch {
	case o.IsControlPlaneNamespace(namespace):
		return RuleControlPlaneNamespace
	case IsSystemNamespace(namespace):
		return RuleSystemNamespace
	default:
		return ""
	}
}

// IsControlPlaneSecret reports whether name is one of the configured control-plane Secrets.
func (o Options) IsControlPlaneSecret(name string) bool {
	return name != "" && slices.Contains(o.ControlPlaneSecrets, name)
}

// AdmitNamespace applies the control-plane-namespace and system-namespace rules to the Kubernetes
// namespace that an environment or application requested. action and target identify the
// request. It returns nil in off mode, logs a would-deny in dryRun, and returns an
// AdmissionPolicyDenied *DeniedError in enforce.
func (o Options) AdmitNamespace(ctx context.Context, action, target, namespace string) error {
	mode := o.EffectiveMode()
	if mode == ModeOff {
		return nil
	}

	rule := o.namespaceRule(namespace)
	return Apply(ctx, mode, Decision{
		Allowed: rule == "",
		Code:    v1.CodeAdmissionPolicyDenied,
		Action:  action,
		Target:  target,
		Rule:    rule,
	})
}

// AdmitSecretReference applies the control-plane admission rules to a Kubernetes Secret that a
// request reads or writes directly, such as the Secret an Applications.Core/secretStores resource
// references. In the control-plane namespace, one of the configured control-plane Secrets violates
// control-plane-secret and any other Secret violates control-plane-namespace. Any Secret in a
// Kubernetes system namespace violates system-namespace. Other Secrets are allowed. It returns
// nil in off mode, logs a would-deny in dryRun, and returns an AdmissionPolicyDenied *DeniedError
// in enforce. Only the Secret's namespace and name are evaluated; its data is never read.
func (o Options) AdmitSecretReference(ctx context.Context, action, target, namespace, name string) error {
	mode := o.EffectiveMode()
	if mode == ModeOff {
		return nil
	}

	rule := o.namespaceRule(namespace)
	if rule == RuleControlPlaneNamespace && o.IsControlPlaneSecret(name) {
		rule = RuleControlPlaneSecret
	}

	return Apply(ctx, mode, Decision{
		Allowed: rule == "",
		Code:    v1.CodeAdmissionPolicyDenied,
		Action:  action,
		Target:  target,
		Rule:    rule,
	})
}
