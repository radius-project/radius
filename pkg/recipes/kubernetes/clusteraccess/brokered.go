// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package clusteraccess

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// NewResolverForMode returns the resolver for an authorization mode. Off and DryRun keep the
// default strategies, including the mounted target kubeconfig. Enforce reaches the target only
// with tokens issuer brokers for the operation held in the context.
func NewResolverForMode(mode authz.Mode, issuer credentialbroker.KubernetesTokenIssuer) (ClusterAccessResolver, error) {
	if (authz.Options{Mode: mode}).EffectiveMode() != authz.ModeEnforce {
		return NewResolver(), nil
	}
	if issuer == nil {
		return nil, fmt.Errorf("authorization mode %q requires the credential broker for Kubernetes target access", mode)
	}
	return &brokeredResolver{mode: mode, issuer: issuer, inCluster: rest.InClusterConfig}, nil
}

// brokeredResolver never reads RADIUS_TARGET_KUBECONFIG or uses the caller's own identity.
type brokeredResolver struct {
	mode      authz.Mode
	issuer    credentialbroker.KubernetesTokenIssuer
	inCluster func() (*rest.Config, error)
}

var _ ClusterAccessResolver = (*brokeredResolver)(nil)

// Resolve returns a configuration that authenticates only with brokered tokens for the held
// operation. A remote target's endpoint comes from the broker; an empty endpoint uses the
// in-cluster address and CA.
func (r *brokeredResolver) Resolve(ctx context.Context, _ *recipes.Configuration) (*rest.Config, error) {
	// Without an in-cluster configuration only a remote endpoint can be reached; RESTConfig
	// refuses an in-cluster token in that case.
	inCluster, _ := r.inCluster()
	return credentialbroker.TargetRESTConfigForMode(ctx, r.mode, mountedNotUsed, r.issuer, HeldGrant(ctx), inCluster)
}

// HeldGrant returns the credential broker grant for the operation held in ctx, or nil when none is held.
func HeldGrant(ctx context.Context) *credentialbroker.Grant {
	op, ok := dataaccess.OperationFromContext(ctx)
	if !ok {
		return nil
	}
	grant := credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work)
	return &grant
}

// ResolveKubeconfigSource always fails: in enforce no consumer reads a kubeconfig file.
func (r *brokeredResolver) ResolveKubeconfigSource(context.Context, *recipes.Configuration) (KubeconfigSource, error) {
	return KubeconfigSource{}, fmt.Errorf("authorization mode %q uses brokered Kubernetes tokens, not a kubeconfig file", r.mode)
}

func mountedNotUsed() (*rest.Config, error) {
	return nil, errors.New("the mounted target kubeconfig is not used in authorization mode enforce")
}
