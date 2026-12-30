// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credential

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/test/testutil"
)

type fakeAzureIssuer struct {
	grants []credentialbroker.Grant
	scopes []string
	err    error
}

func (f *fakeAzureIssuer) AzureToken(_ context.Context, grant credentialbroker.Grant, scope string) (*credentialbroker.AzureToken, error) {
	f.grants = append(f.grants, grant)
	f.scopes = append(f.scopes, scope)
	if f.err != nil {
		return nil, f.err
	}
	return &credentialbroker.AzureToken{Token: "brokered", ExpiresOn: time.Unix(1700000000, 0)}, nil
}

func TestBrokeredCredential(t *testing.T) {
	op := testutil.HeldOperation("/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c", "write")
	held := dataaccess.WithOperation(t.Context(), op)
	arm := []string{credentialbroker.AzureResourceManagerScope}
	tests := []struct {
		name      string
		noIssuer  bool
		ctx       context.Context
		scopes    []string
		claims    string
		tenant    string
		brokerErr error
		wantErr   string
	}{
		{name: "requires an issuer", noIssuer: true, wantErr: `authorization mode "enforce" requires the credential broker`},
		{name: "broker ARM scope", ctx: held, scopes: arm},
		{name: "SDK ARM audience scope", ctx: held, scopes: []string{"https://management.core.windows.net//.default"}},
		{name: "no held operation", ctx: t.Context(), scopes: arm, wantErr: "require a held operation"},
		{name: "non-ARM scope", ctx: held, scopes: []string{"https://vault.azure.net/.default"}, wantErr: "are issued only for scope"},
		{name: "sovereign cloud scope", ctx: held, scopes: []string{"https://management.core.chinacloudapi.cn//.default"}, wantErr: "are issued only for scope"},
		{name: "multiple scopes", ctx: held, scopes: append(arm, arm...), wantErr: "are issued only for scope"},
		{name: "claims challenge", ctx: held, scopes: arm, claims: `{"access_token":{}}`, wantErr: "can't satisfy a claims challenge"},
		{name: "auxiliary tenant", ctx: held, scopes: arm, tenant: "other", wantErr: `not tenant "other"`},
		{name: "broker denies", ctx: held, scopes: arm, brokerErr: errors.New("denied"), wantErr: "requesting brokered azure credentials: denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issuer := &fakeAzureIssuer{err: tt.brokerErr}
			var tokenIssuer credentialbroker.AzureTokenIssuer = issuer
			if tt.noIssuer {
				tokenIssuer = nil
			}
			cred, err := NewBrokeredCredential(authz.ModeEnforce, tokenIssuer)
			if tt.noIssuer {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			token, err := cred.GetToken(tt.ctx, policy.TokenRequestOptions{Scopes: tt.scopes, Claims: tt.claims, TenantID: tt.tenant, EnableCAE: true})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "brokered", token.Token)
			require.Equal(t, time.Unix(1700000000, 0), token.ExpiresOn)
			require.Equal(t, []credentialbroker.Grant{credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work)}, issuer.grants)
			require.Equal(t, arm, issuer.scopes)
		})
	}
}
