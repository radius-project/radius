// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"context"
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	kube_rest "k8s.io/client-go/rest"
)

// ControllerClusterID names the control-plane cluster in controller source
// provenance. Controller sources are read only from the cluster UCP runs in.
const ControllerClusterID = "radius-control-plane"

// controllerReadTimeout bounds each live control-plane read.
const controllerReadTimeout = 30 * time.Second

// controlPlaneRESTConfig reads only the in-cluster service account. A local
// kubeconfig's current context may name another cluster, whose namespace UIDs
// would revoke this control plane's work, so an out-of-cluster UCP has no
// controller authority.
func controlPlaneRESTConfig() (*kube_rest.Config, error) {
	return kube_rest.InClusterConfig()
}

// newControllerHost builds the controller host when component authorization
// is not off. A construction failure is logged and returns nil, leaving
// controller execution unavailable without stopping UCP.
func newControllerHost(ctx context.Context, config *Config, db database.Client, loadConfig func() (*kube_rest.Config, error)) *execution.ControllerHost {
	if config.Authorization.EffectiveMode() == authz.ModeOff {
		return nil
	}
	host, err := buildControllerHost(config, db, loadConfig)
	if err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Controller execution authority unavailable")
		return nil
	}
	return host
}

func buildControllerHost(config *Config, db database.Client, loadConfig func() (*kube_rest.Config, error)) (*execution.ControllerHost, error) {
	restConfig, err := loadConfig()
	if err != nil {
		return nil, fmt.Errorf("get in-cluster control-plane Kubernetes config: %w", err)
	}
	restConfig.Timeout = controllerReadTimeout
	kubeutil.ApplyQPSAndBurst(restConfig, kubeutil.DefaultServerQPS, kubeutil.DefaultServerBurst)
	sources, err := kubeauthz.NewSourceVerifier(ControllerClusterID, restConfig)
	if err != nil {
		return nil, err
	}
	catalog, err := authorization.NewCatalog(nil)
	if err != nil {
		return nil, fmt.Errorf("create controller catalog: %w", err)
	}
	return execution.NewControllerHost(execution.ControllerHostOptions{
		Store:         execution.NewStore(db, time.Now).WithNonEnforceConfirmation(config.ExecutionModeFence.ConfirmNonEnforceStopped),
		Catalog:       catalog,
		Sources:       sources,
		Authorization: config.Authorization,
		ClusterID:     ControllerClusterID,
		Now:           time.Now,
	})
}
