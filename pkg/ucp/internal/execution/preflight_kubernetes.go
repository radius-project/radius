// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

// kubernetesPlanePrefix is the lowercased prefix of the targets of the
// deployment engine's Kubernetes extension operations.
const kubernetesPlanePrefix = "/planes/kubernetes/"

// kubernetesExtension is the extension name the engine reports for a Bicep
// `extension kubernetes` resource.
const kubernetesExtension = "Kubernetes"

// ErrKubernetesNamespaceUnbound denies a deployment with a Kubernetes extension
// operation outside every namespace UCP binds to an environment the deployment
// binds, including a cluster-scoped resource, which has no namespace. See
// Authority.checkKubernetesNamespaces.
var ErrKubernetesNamespaceUnbound = errors.New("the deployment reads or writes a Kubernetes resource outside a namespace bound to an environment the deployment binds")

var kubernetesTargetPattern = regexp.MustCompile(`^/planes/kubernetes/local/namespaces/([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)/providers/(core|[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?)/([A-Z][A-Za-z0-9]{0,62})/([a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?)$`)

// KubernetesOperation is a Kubernetes extension operation that preflight
// reports. The engine sends it to the Kubernetes API server with a
// broker-issued token, not through UCP, so it is not a route.
type KubernetesOperation struct {
	// Method is PUT for a write and GET for a read of an existing resource.
	Method string
	// Namespace is the resource's namespace.
	Namespace string
	// Type is {group}/{Kind}; the core group is core.
	Type string
	// Name is the resource's name.
	Name string
}

// isKubernetesPath reports whether path is on the Kubernetes plane.
func isKubernetesPath(path string) bool {
	return strings.HasPrefix(strings.ToLower(path), kubernetesPlanePrefix)
}

// kubernetesTarget parses id, a Kubernetes extension target. A target on the
// Kubernetes plane outside a namespace is ErrKubernetesNamespaceUnbound.
func kubernetesTarget(id string) (KubernetesOperation, error) {
	match := kubernetesTargetPattern.FindStringSubmatch(id)
	if match == nil {
		if !strings.Contains(strings.ToLower(id), "/namespaces/") {
			return KubernetesOperation{}, fmt.Errorf("%w: preflight Kubernetes target is not namespaced", ErrKubernetesNamespaceUnbound)
		}
		return KubernetesOperation{}, fmt.Errorf("preflight target %q is not one namespaced Kubernetes resource", id)
	}
	return KubernetesOperation{Namespace: match[1], Type: match[3] + "/" + match[5], Name: match[6]}, nil
}

// kubernetes records op, a Kubernetes extension operation on id: a write or
// a read of an existing resource. The engine reports a write's body only when
// it knows every value before it runs, and UCP neither requires nor pins it:
// the engine sends the write to the Kubernetes API server, not through UCP.
// Its references may only order it after other operations.
func (e *expansion) kubernetes(op preflight.Operation, id string) error {
	k, err := kubernetesTarget(id)
	if err != nil {
		return err
	}
	switch {
	case op.Kind != preflight.KindWrite && op.Kind != preflight.KindRead:
		return fmt.Errorf("preflight Kubernetes operation %q is not a write or read", op.OperationID)
	case op.Kind == preflight.KindWrite && *op.Method != http.MethodPut,
		op.Kind == preflight.KindRead && *op.Method != http.MethodGet:
		return fmt.Errorf("preflight operation %q is not a concrete %s", op.OperationID, kindMethods[op.Kind])
	case op.Type == nil || *op.Type != k.Type:
		return fmt.Errorf("preflight operation %q type does not match its target", op.OperationID)
	case op.Extension == nil || !strings.EqualFold(*op.Extension, kubernetesExtension):
		return fmt.Errorf("preflight operation %q on a Kubernetes target is not a Kubernetes extension operation", op.OperationID)
	case op.ActionName != nil || len(op.Children) > 0:
		return fmt.Errorf("preflight Kubernetes operation %q has an action name or children", op.OperationID)
	case op.Kind == preflight.KindRead && op.Body != nil:
		return fmt.Errorf("preflight read %q reports a request body", op.OperationID)
	}
	for _, ref := range op.References {
		if ref.Kind != preflight.ReferenceDependency {
			return fmt.Errorf("preflight Kubernetes operation %q has a %s reference", op.OperationID, ref.Kind)
		}
		if err := e.reference(ref); err != nil {
			return err
		}
	}
	k.Method = *op.Method
	for _, existing := range e.kubernetesOperations {
		if existing == k {
			return nil
		}
	}
	e.kubernetesOperations = append(e.kubernetesOperations, k)
	return nil
}

// checkKubernetesNamespaces approves plan's Kubernetes extension operations.
// Each must be in the Kubernetes namespace of an environment the plan binds:
// the namespace the expansion's own write of that environment names, with an
// empty one resolved to the deployment target's default as the resource
// provider resolves it, else the namespace the existing environment's stored
// record names. It returns the sorted, distinct namespaces the operations use,
// which the approval carries to the credential broker.
func (a *Authority) checkKubernetesNamespaces(ctx context.Context, req *http.Request, plan DeploymentPlan) ([]string, error) {
	if len(plan.Kubernetes) == 0 {
		return nil, nil
	}
	environments := scopeIDs(plan.Bounds.Environment, plan.Bounds.Environments)
	if len(environments) == 0 {
		return nil, badRequest(fmt.Errorf("%w: the deployment names no environment", ErrKubernetesNamespaceUnbound))
	}
	bound := make([]string, 0, len(environments))
	for _, environment := range environments {
		namespace, err := a.kubernetesNamespace(ctx, req, plan, environment)
		if err != nil {
			return nil, err
		}
		if namespace != "" {
			bound = append(bound, namespace)
		}
	}
	var namespaces []string
	for _, op := range plan.Kubernetes {
		if !slices.Contains(bound, op.Namespace) {
			return nil, badRequest(ErrKubernetesNamespaceUnbound)
		}
		namespaces = append(namespaces, op.Namespace)
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces), nil
}

// kubernetesNamespace returns the Kubernetes namespace environment binds, or
// "" when it binds none.
func (a *Authority) kubernetesNamespace(ctx context.Context, req *http.Request, plan DeploymentPlan, environment string) (string, error) {
	if written, ok := plan.EnvironmentNamespaces[strings.ToLower(environment)]; ok {
		switch {
		case !written.Defaulted:
			return written.Name, nil
		case a.options.DefaultKubernetesNamespace == "":
			return "", denial(v1.CodeAuthorizationUnavailable, req, errors.New("Kubernetes extension resources require the deployment target's default namespace"))
		default:
			return a.options.DefaultKubernetesNamespace, nil
		}
	}
	if a.options.Environments == nil {
		return "", denial(v1.CodeAuthorizationUnavailable, req, errors.New("Kubernetes extension resources require an environment reader"))
	}
	namespace, err := a.options.Environments.KubernetesNamespace(ctx, environment)
	if errors.Is(err, ErrEnvironmentNotFound) {
		return "", denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if err != nil {
		return "", denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	return namespace, nil
}
