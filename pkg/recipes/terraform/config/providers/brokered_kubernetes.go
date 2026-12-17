// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package providers

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"

	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

// Terraform kubernetes provider arguments for a brokered token.
// https://registry.terraform.io/providers/hashicorp/kubernetes/latest/docs#argument-reference
const (
	kubernetesHostParam          = "host"
	kubernetesTokenParam         = "token"
	kubernetesCAParam            = "cluster_ca_certificate"
	kubernetesTLSServerNameParam = "tls_server_name"
)

// brokeredKubernetesProvider configures the kubernetes provider with a token that broker issues
// for the operation held in the BuildConfig context. It never uses a mounted target kubeconfig or
// dynamic-rp's own service account.
type brokeredKubernetesProvider struct {
	mode      authz.Mode
	broker    credentialbroker.KubernetesTokenIssuer
	inCluster func() (*rest.Config, error)
}

// BuildConfig renders the API server, CA and brokered token. The broker names the remote target's
// API server; an empty endpoint means the control-plane cluster, reached at dynamic-rp's in-cluster
// address. Terraform does not refresh the token, so an apply that outlives its expiration fails.
func (p *brokeredKubernetesProvider) BuildConfig(ctx context.Context, _ *recipes.Configuration) (map[string]any, error) {
	token, err := BrokeredToken(ctx, p.mode, "kubernetes provider credentials", p.broker, credentialbroker.KubernetesTokenIssuer.KubernetesToken)
	if err != nil {
		return nil, err
	}
	host, ca, serverName := token.Endpoint.Server, token.Endpoint.CertificateAuthorityData, token.Endpoint.TLSServerName
	if host == "" {
		if host, ca, serverName, err = p.inClusterEndpoint(); err != nil {
			return nil, err
		}
	}
	server, err := url.Parse(host)
	if err != nil || server.Scheme != "https" || server.Host == "" {
		return nil, errors.New("brokered kubernetes endpoint must be an https URL")
	}

	config := map[string]any{
		kubernetesHostParam:  host,
		kubernetesTokenParam: token.Token,
	}
	if len(ca) > 0 {
		config[kubernetesCAParam] = string(ca)
	}
	if serverName != "" {
		config[kubernetesTLSServerNameParam] = serverName
	}
	return config, nil
}

// inClusterEndpoint returns dynamic-rp's in-cluster API server address and CA, without its credential.
func (p *brokeredKubernetesProvider) inClusterEndpoint() (string, []byte, string, error) {
	config, err := p.inCluster()
	if err != nil {
		return "", nil, "", fmt.Errorf("brokered kubernetes token is for the in-cluster API server: %w", err)
	}
	ca := config.TLSClientConfig.CAData
	if len(ca) == 0 && config.TLSClientConfig.CAFile != "" {
		if ca, err = os.ReadFile(config.TLSClientConfig.CAFile); err != nil {
			return "", nil, "", fmt.Errorf("reading the in-cluster API server CA: %w", err)
		}
	}
	if len(ca) == 0 {
		return "", nil, "", errors.New("brokered kubernetes token is for the in-cluster API server, but its CA is unavailable")
	}
	return config.Host, ca, config.TLSClientConfig.ServerName, nil
}
