// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credential

import (
	"context"
	"errors"
	"fmt"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes/kubernetes/clusteraccess"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

var _ azcore.TokenCredential = (*BrokeredCredential)(nil)

// armScopes are the public-cloud Azure Resource Manager scopes Azure SDK clients request. All of
// them name the same resource, so each is served with the broker's AzureResourceManagerScope.
var armScopes = map[string]bool{
	credentialbroker.AzureResourceManagerScope:      true,
	"https://management.azure.com//.default":        true,
	"https://management.core.windows.net/.default":  true,
	"https://management.core.windows.net//.default": true,
}

// BrokeredCredential is the Azure credential a resource provider uses in authorization mode
// enforce. It never reads the registered credential or the pod's workload identity: each token
// comes from the credential broker for the operation held in the request context.
type BrokeredCredential struct {
	mode   authz.Mode
	issuer credentialbroker.AzureTokenIssuer
}

// NewBrokeredCredential returns a credential that requests Azure Resource Manager tokens from
// issuer. It fails when issuer is nil, because enforce has no other source of Azure tokens.
func NewBrokeredCredential(mode authz.Mode, issuer credentialbroker.AzureTokenIssuer) (*BrokeredCredential, error) {
	if issuer == nil {
		return nil, fmt.Errorf("authorization mode %q requires the credential broker for Azure credentials", mode)
	}
	return &BrokeredCredential{mode: mode, issuer: issuer}, nil
}

// GetToken returns a brokered Azure Resource Manager token for the operation held in ctx. It fails
// without a held operation, for any scope other than Azure Resource Manager in the public cloud, and
// for a request with claims or a tenant: the broker issues only a plain token for the registered
// credential's tenant, so it can't satisfy a claims challenge or an auxiliary tenant. EnableCAE only
// says the client can handle a CAE challenge, which Azure SDK clients always set, so a token without
// CAE still satisfies it.
func (c *BrokeredCredential) GetToken(ctx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	if options.Claims != "" {
		return azcore.AccessToken{}, fmt.Errorf("azure credentials in authorization mode %q can't satisfy a claims challenge", c.mode)
	}
	if options.TenantID != "" {
		return azcore.AccessToken{}, fmt.Errorf("azure credentials in authorization mode %q are issued only for the registered credential's tenant, not tenant %q", c.mode, options.TenantID)
	}
	if len(options.Scopes) != 1 || !armScopes[options.Scopes[0]] {
		return azcore.AccessToken{}, fmt.Errorf("azure credentials in authorization mode %q are issued only for scope %q, not %v",
			c.mode, credentialbroker.AzureResourceManagerScope, options.Scopes)
	}
	grant := clusteraccess.HeldGrant(ctx)
	if grant == nil {
		return azcore.AccessToken{}, fmt.Errorf("azure credentials in authorization mode %q require a held operation", c.mode)
	}
	token, err := c.issuer.AzureToken(ctx, *grant, credentialbroker.AzureResourceManagerScope)
	if err != nil {
		return azcore.AccessToken{}, fmt.Errorf("requesting brokered azure credentials: %w", err)
	}
	if token == nil {
		return azcore.AccessToken{}, errors.New("credential broker returned no Azure token")
	}
	return azcore.AccessToken{Token: token.Token, ExpiresOn: token.ExpiresOn}, nil
}
