// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package providers

import (
	"context"
	"errors"
	"fmt"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/kubernetes/clusteraccess"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// awsSessionTokenParam is the AWS provider argument for a temporary credential's session token.
const awsSessionTokenParam = "token"

// GetBrokeredTerraformProviders returns the UCP-configured Terraform providers for authorization
// mode enforce. They never read registered UCP credentials: AWS uses a temporary
// credential the broker issues for the operation held in the context, and Azure fails closed.
func GetBrokeredTerraformProviders(mode authz.Mode, broker credentialbroker.AWSTokenIssuer) map[string]Provider {
	return map[string]Provider{
		AWSProviderName:        NewBrokeredAWSProvider(mode, broker),
		AzureProviderName:      NewBrokeredAzureProvider(mode),
		KubernetesProviderName: newKubernetesProvider(clusteraccess.NewResolver()),
	}
}

type brokeredAWSProvider struct {
	mode   authz.Mode
	broker credentialbroker.AWSTokenIssuer
}

// NewBrokeredAWSProvider returns an AWS provider configured with a temporary credential that
// broker issues for the operation held in the BuildConfig context.
func NewBrokeredAWSProvider(mode authz.Mode, broker credentialbroker.AWSTokenIssuer) Provider {
	return &brokeredAWSProvider{mode: mode, broker: broker}
}

// BuildConfig renders the broker's access key, secret key and session token. The region comes
// from the Environment's AWS scope, or from the token when the Environment has none. Terraform
// does not refresh the credential, so an apply that outlives the token's expiration fails.
func (p *brokeredAWSProvider) BuildConfig(ctx context.Context, envConfig *recipes.Configuration) (map[string]any, error) {
	region, err := (&awsProvider{}).parseScope(ctx, envConfig)
	if err != nil {
		return nil, err
	}
	op, ok := dataaccess.OperationFromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("aws provider credentials in authorization mode %q require a held operation", p.mode)
	}
	if p.broker == nil {
		return nil, fmt.Errorf("aws provider credentials in authorization mode %q require a credential broker", p.mode)
	}
	token, err := p.broker.AWSToken(ctx, credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work))
	if err != nil {
		return nil, fmt.Errorf("requesting brokered aws provider credentials: %w", err)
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

type brokeredAzureProvider struct {
	mode authz.Mode
}

// NewBrokeredAzureProvider returns an azurerm provider that fails closed. The broker issues only
// Azure Resource Manager access tokens, and the azurerm provider cannot authenticate with a
// static access token, so configuring it would require the registered credential itself.
func NewBrokeredAzureProvider(mode authz.Mode) Provider {
	return &brokeredAzureProvider{mode: mode}
}

// BuildConfig always returns an error.
func (p *brokeredAzureProvider) BuildConfig(context.Context, *recipes.Configuration) (map[string]any, error) {
	return nil, errors.New("azurerm provider credentials are not available in authorization mode " + string(p.mode) +
		": the credential broker issues only Azure Resource Manager access tokens, which the azurerm provider cannot use")
}
