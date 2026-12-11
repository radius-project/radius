// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package providers

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/kubernetes/clusteraccess"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

// awsSessionTokenParam is the AWS provider argument for a temporary credential's session token.
const awsSessionTokenParam = "token"

// GetBrokeredTerraformProviders returns the UCP-configured Terraform providers for authorization
// mode enforce. They never read registered UCP credentials: AWS uses a temporary
// credential the broker issues for the operation held in the context, Kubernetes uses a brokered
// service account token for the control-plane or remote target cluster, and Azure fails closed.
func GetBrokeredTerraformProviders(mode authz.Mode, broker credentialbroker.AWSTokenIssuer, kubernetes credentialbroker.KubernetesTokenIssuer) map[string]Provider {
	return map[string]Provider{
		AWSProviderName:        &brokeredAWSProvider{mode: mode, broker: broker},
		AzureProviderName:      &brokeredAzureProvider{mode: mode},
		KubernetesProviderName: &brokeredKubernetesProvider{mode: mode, broker: kubernetes, inCluster: rest.InClusterConfig},
	}
}

// BrokeredToken calls issue on broker with the grant for the operation held in ctx. what names the
// credential in errors. It fails without a held operation or a broker.
func BrokeredToken[I any, T any](ctx context.Context, mode authz.Mode, what string, broker I, issue func(I, context.Context, credentialbroker.Grant) (*T, error)) (*T, error) {
	grant := clusteraccess.HeldGrant(ctx)
	if grant == nil {
		return nil, fmt.Errorf("%s in authorization mode %q require a held operation", what, mode)
	}
	if any(broker) == nil {
		return nil, fmt.Errorf("%s in authorization mode %q require a credential broker", what, mode)
	}
	token, err := issue(broker, ctx, *grant)
	if err != nil {
		return nil, fmt.Errorf("requesting brokered %s: %w", what, err)
	}
	return token, nil
}

// brokeredAWSProvider configures the AWS provider with a temporary credential that broker issues
// for the operation held in the BuildConfig context.
type brokeredAWSProvider struct {
	mode   authz.Mode
	broker credentialbroker.AWSTokenIssuer
}

// BuildConfig renders the broker's access key, secret key and session token. The region comes
// from the Environment's AWS scope, or from the token when the Environment has none. Terraform
// does not refresh the credential, so an apply that outlives the token's expiration fails.
func (p *brokeredAWSProvider) BuildConfig(ctx context.Context, envConfig *recipes.Configuration) (map[string]any, error) {
	region, err := (&awsProvider{}).parseScope(ctx, envConfig)
	if err != nil {
		return nil, err
	}
	token, err := BrokeredToken(ctx, p.mode, "aws provider credentials", p.broker, credentialbroker.AWSTokenIssuer.AWSToken)
	if err != nil {
		return nil, err
	}
	if region == "" {
		region = token.Region
	}
	config := map[string]any{
		awsAccessKeyParam:    token.AccessKeyID,
		awsSecretKeyParam:    token.SecretAccessKey,
		awsSessionTokenParam: token.SessionToken,
	}
	if region != "" {
		config[awsRegionParam] = region
	}
	return config, nil
}

// brokeredAzureProvider is an azurerm provider that fails closed. The broker issues only Azure
// Resource Manager access tokens, and the azurerm provider cannot authenticate with a static
// access token, so configuring it would require the registered credential itself.
type brokeredAzureProvider struct {
	mode authz.Mode
}

// BuildConfig always returns an error.
func (p *brokeredAzureProvider) BuildConfig(context.Context, *recipes.Configuration) (map[string]any, error) {
	return nil, errors.New("azurerm provider credentials are not available in authorization mode " + string(p.mode) +
		": the credential broker issues only Azure Resource Manager access tokens, which the azurerm provider cannot use")
}
