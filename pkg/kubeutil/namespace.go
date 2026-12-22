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

package kubeutil

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/kubernetes"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
)

// PatchNamespace creates a new namespace with the given name and labels it with the given label, then applies it to the
// cluster. It returns an error if the patch operation fails.
func PatchNamespace(ctx context.Context, client runtime_client.Client, namespace string) error {
	ns := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]any{
				"name": namespace,
				"labels": map[string]any{
					kubernetes.LabelManagedBy: kubernetes.LabelManagedByRadiusRP,
				},
			},
		},
	}

	// Using runtime_client.Apply patch type for server-side apply with namespace resources.
	// The new client.Client.Apply() API requires ApplyConfiguration types which are
	// not straightforward to generate for dynamic/unstructured resources.
	//nolint:staticcheck // SA1019: runtime_client.Apply will be replaced when ApplyConfiguration support is available
	err := client.Patch(ctx, ns, runtime_client.Apply, &runtime_client.PatchOptions{FieldManager: kubernetes.FieldManager})
	if err != nil {
		return fmt.Errorf("error applying namespace: %w", err)
	}

	return nil
}

// CreateNamespace creates a namespace for an environment or application with the Pod Security labels
// selected by opts and the LabelCreatedBy marker. When the namespace already exists, it adds only the Pod Security labels that are
// not already set, so labels an operator set are never changed. In off mode it creates the namespace
// without labels and does not read or change an existing namespace. action and resource identify the
// request for logging. resource is also the environment or application the namespace is created for;
// it is recorded in the AnnotationCreatedFor annotation that UCP reads in enforce. It returns whether
// the namespace was created and the labels Radius added.
func CreateNamespace(ctx context.Context, client runtime_client.Client, name string, opts authz.Options, action, resource string) (bool, map[string]string, error) {
	labels := opts.PodSecurityLabels(name)
	// The marker records that Radius created the namespace, so rad uninstall kubernetes --purge can delete it without
	// touching a namespace that existed before Radius used it. It is set only on create and is not returned as added.
	createLabels := maps.Clone(labels)
	if createLabels == nil {
		createLabels = map[string]string{}
	}
	createLabels[kubernetes.LabelCreatedBy] = kubernetes.LabelCreatedByRadius
	var annotations map[string]string
	if resource != "" {
		annotations = map[string]string{kubernetes.AnnotationCreatedFor: strings.ToLower(resource)}
	}
	err := client.Create(ctx, &corev1.Namespace{Name: name, Labels: createLabels, Annotations: annotations})
	if err == nil {
		return true, labels, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return false, nil, err
	}

	added, err := AddPodSecurityLabels(ctx, client, &corev1.Namespace{Name: name}, opts, action, resource)
	return false, added, err
}

// AddPodSecurityLabels adds the Pod Security labels opts selects for ns that are not already set and
// returns the labels it added. Off mode adds none. In dryRun the labels only warn and audit, so a
// failure to add them is logged as a would-deny and does not change the outcome. In enforce the
// enforce label is the control itself, so a failure is returned. action and resource identify the
// request for logging.
func AddPodSecurityLabels(ctx context.Context, client runtime_client.Client, ns *corev1.Namespace, opts authz.Options, action, resource string) (map[string]string, error) {
	labels := opts.PodSecurityLabels(ns.Name)
	added, err := AddMissingNamespaceLabels(ctx, client, ns, labels)
	if err == nil || opts.EffectiveMode() != authz.ModeDryRun {
		return added, err
	}

	ucplog.FromContextOrDiscard(ctx).Info("authorization check would deny request",
		authz.LogFieldWouldDeny, true,
		authz.LogFieldCode, v1.CodeAuthorizationUnavailable,
		authz.LogFieldAction, action,
		authz.LogFieldTarget, resource,
		authz.LogFieldRule, authz.RulePodSecurityLabels,
		"namespace", ns.Name,
		"labels", labels,
		"reason", err.Error())
	return nil, nil
}

// AddMissingNamespaceLabels adds the entries of labels whose keys are not already set on ns and
// returns the labels it added. Conflicting patches retry against fresh labels so concurrent operator
// changes are preserved.
func AddMissingNamespaceLabels(ctx context.Context, client runtime_client.Client, ns *corev1.Namespace, labels map[string]string) (map[string]string, error) {
	if len(labels) == 0 {
		return nil, nil
	}

	var added map[string]string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := client.Get(ctx, runtime_client.ObjectKey{Name: ns.Name}, ns); err != nil {
			return err
		}
		missing := authz.MissingLabels(ns.Labels, labels)
		if len(missing) == 0 {
			return nil
		}

		base := ns.DeepCopy()
		if ns.Labels == nil {
			ns.Labels = map[string]string{}
		}
		maps.Copy(ns.Labels, missing)

		patch := runtime_client.MergeFromWithOptions(base, runtime_client.MergeFromWithOptimisticLock{})
		if err := client.Patch(ctx, ns, patch); err != nil {
			return err
		}
		added = missing
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add Pod Security labels to namespace %q: %w", ns.Name, err)
	}

	return added, nil
}

// ErrTargetUnidentified marks a failure to read the deployment-target cluster's kube-system
// namespace, as distinct from a failure to read the control-plane cluster's.
var ErrTargetUnidentified = errors.New("failed to identify deployment-target cluster")

// DeploymentTargetAuthorization scopes namespace admission and Pod Security labels to the
// deployment target. A kubeconfig can point back at the control-plane cluster through a
// different address, so only different live kube-system namespace UIDs establish separation.
// Identity is needed only for a namespace that would otherwise be protected. action and target
// identify the request for logging.
//
// When the target cannot be identified, enforce returns the error. dryRun must not change the
// outcome, so it logs a would-deny and returns opts unchanged: the target is treated as the
// control-plane cluster, which only logs further would-denies and adds no Pod Security labels.
func DeploymentTargetAuthorization(ctx context.Context, opts authz.Options, controlPlane, target runtime_client.Client, action, resource, namespace string) (authz.Options, error) {
	mode := opts.EffectiveMode()
	if mode == authz.ModeOff || !opts.IsControlPlaneNamespace(namespace) || os.Getenv(TargetKubeconfigEnvVar) == "" {
		return opts, nil
	}

	distinct, err := targetClusterIsDistinct(ctx, controlPlane, target)
	if err != nil {
		if mode != authz.ModeDryRun {
			return opts, err
		}
		ucplog.FromContextOrDiscard(ctx).Info("authorization check would deny request",
			authz.LogFieldWouldDeny, true,
			authz.LogFieldCode, v1.CodeAuthorizationUnavailable,
			authz.LogFieldAction, action,
			authz.LogFieldTarget, resource,
			authz.LogFieldRule, authz.RuleControlPlaneNamespace,
			"namespace", namespace,
			"reason", err.Error())
		return opts, nil
	}

	opts.TargetClusterIsDistinct = distinct
	return opts, nil
}

// targetClusterIsDistinct reports whether the live kube-system namespace UIDs of the two clusters differ.
func targetClusterIsDistinct(ctx context.Context, controlPlane, target runtime_client.Client) (bool, error) {
	if controlPlane == nil || target == nil {
		return false, fmt.Errorf("cannot identify deployment target without both Kubernetes clients")
	}

	controlPlaneSystem := &corev1.Namespace{}
	if err := controlPlane.Get(ctx, runtime_client.ObjectKey{Name: "kube-system"}, controlPlaneSystem); err != nil {
		return false, fmt.Errorf("failed to identify control-plane cluster: %w", err)
	}
	targetSystem := &corev1.Namespace{}
	if err := target.Get(ctx, runtime_client.ObjectKey{Name: "kube-system"}, targetSystem); err != nil {
		return false, fmt.Errorf("%w: %w", ErrTargetUnidentified, err)
	}
	if controlPlaneSystem.UID == "" || targetSystem.UID == "" {
		return false, fmt.Errorf("cannot identify deployment target: kube-system namespace UID is empty")
	}

	return controlPlaneSystem.UID != targetSystem.UID, nil
}
