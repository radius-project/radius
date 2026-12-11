// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package controller

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/config"
	"k8s.io/apimachinery/pkg/util/validation"
)

// controllerConnection preserves the legacy connection only in Off. Enabled
// controllers must not use the Kubernetes aggregation endpoint's ambient user.
func controllerConnection(options hostoptions.HostOptions) (sdk.Connection, error) {
	if options.Config == nil {
		return nil, fmt.Errorf("controller requires host configuration")
	}
	authorization := options.Config.Authorization
	mode, err := authz.ParseMode(string(authorization.Mode))
	if err != nil {
		return nil, err
	}
	if mode == authz.ModeOff {
		if options.UCPConnection == nil {
			return nil, fmt.Errorf("controller requires a UCP connection")
		}
		return options.UCPConnection, nil
	}
	if err := authorization.ValidateTLSProvider(); err != nil {
		return nil, err
	}
	scheme := "https"
	if authorization.EffectiveTLSProvider() == authz.TLSProviderExternal {
		scheme = "http"
	}
	ucp := options.Config.UCP
	if ucp.Kind != config.UCPConnectionKindDirect || ucp.Direct == nil {
		return nil, fmt.Errorf("authenticated controller requires a direct internal UCP connection")
	}
	endpoint, err := url.Parse(ucp.Direct.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse controller UCP endpoint: %w", err)
	}
	host, _, hostErr := mtls.NormalizeComponentHost(endpoint.Hostname(), authorization.Namespace, []string{"ucp"})
	host = strings.TrimSuffix(host, ".")
	service := "ucp." + authorization.Namespace + ".svc"
	if len(validation.IsDNS1123Label(authorization.Namespace)) != 0 || hostErr != nil ||
		endpoint.Scheme != scheme ||
		!strings.EqualFold(host, service) && !strings.EqualFold(host, service+".cluster.local") ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, fmt.Errorf("authenticated controller requires the canonical %s UCP service endpoint", scheme)
	}
	// The shared connection enforces the selected TLS provider and reads only
	// UCP's token. UCP verifies its audience and caller identity offline.
	return config.NewConnectionFromUCPConfig(&ucp, options.K8sConfig, authorization)
}
