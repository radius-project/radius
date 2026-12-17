// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package providers

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

type providerBroker struct {
	grants []credentialbroker.Grant
	err    error
}

func (b *providerBroker) AWSToken(_ context.Context, grant credentialbroker.Grant) (*credentialbroker.AWSToken, error) {
	b.grants = append(b.grants, grant)
	if b.err != nil {
		return nil, b.err
	}
	return &credentialbroker.AWSToken{
		AccessKeyID: "BROKEREDACCESSKEY", SecretAccessKey: "brokered-secret", SessionToken: "brokered-session",
		Expiration: time.Now().Add(time.Hour), AccountID: "123456789012", Region: "us-west-2",
	}, nil
}

func providerOperation() dataaccess.Operation {
	return dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: "record", OperationID: "operation"},
		Attempt:  execution.Attempt{ID: "attempt", Generation: 3},
		Work: execution.RoutedWork{
			ResourceID: "/planes/radius/local/resourceGroups/rg/providers/Applications.Datastores/redisCaches/cache",
			Action:     "write",
		},
	}
}

func awsScopedConfig(region string) *recipes.Configuration {
	return &recipes.Configuration{Providers: datamodel.Providers{AWS: datamodel.ProvidersAWS{
		Scope: "/planes/aws/aws/accounts/123456789012/regions/" + region,
	}}}
}

func TestBrokeredAWSProviderUsesOperationToken(t *testing.T) {
	op := providerOperation()
	ctx := dataaccess.WithOperation(t.Context(), op)
	want := credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work)

	t.Run("environment region", func(t *testing.T) {
		broker := &providerBroker{}
		config, err := (&brokeredAWSProvider{mode: authz.ModeEnforce, broker: broker}).BuildConfig(ctx, awsScopedConfig("eu-west-1"))
		require.NoError(t, err)
		require.Equal(t, map[string]any{
			awsRegionParam:       "eu-west-1",
			awsAccessKeyParam:    "BROKEREDACCESSKEY",
			awsSecretKeyParam:    "brokered-secret",
			awsSessionTokenParam: "brokered-session",
		}, config)
		require.Equal(t, []credentialbroker.Grant{want}, broker.grants)
	})

	t.Run("token region without environment scope", func(t *testing.T) {
		broker := &providerBroker{}
		config, err := (&brokeredAWSProvider{mode: authz.ModeEnforce, broker: broker}).BuildConfig(ctx, &recipes.Configuration{})
		require.NoError(t, err)
		require.Equal(t, "us-west-2", config[awsRegionParam])
		require.Equal(t, "brokered-session", config[awsSessionTokenParam])
		require.NotContains(t, config, awsIRSAProvider)
	})
}

func TestBrokeredAWSProviderFailsClosed(t *testing.T) {
	op := providerOperation()
	for name, tc := range map[string]struct {
		held   bool
		broker *providerBroker
		env    *recipes.Configuration
		calls  int
	}{
		"no operation":   {broker: &providerBroker{}, env: awsScopedConfig("us-east-1")},
		"no broker":      {held: true, env: awsScopedConfig("us-east-1")},
		"broker refuses": {held: true, broker: &providerBroker{err: errors.New("denied")}, env: awsScopedConfig("us-east-1"), calls: 1},
		"invalid scope":  {held: true, broker: &providerBroker{}, env: &recipes.Configuration{Providers: datamodel.Providers{AWS: datamodel.ProvidersAWS{Scope: "invalid"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			var issuer credentialbroker.AWSTokenIssuer
			if tc.broker != nil {
				issuer = tc.broker
			}
			ctx := t.Context()
			if tc.held {
				ctx = dataaccess.WithOperation(ctx, op)
			}
			config, err := (&brokeredAWSProvider{mode: authz.ModeEnforce, broker: issuer}).BuildConfig(ctx, tc.env)
			require.Error(t, err)
			require.Nil(t, config)
			if tc.broker != nil {
				require.Len(t, tc.broker.grants, tc.calls)
			}
		})
	}
}

func TestBrokeredAzureProviderFailsClosed(t *testing.T) {
	ctx := dataaccess.WithOperation(t.Context(), providerOperation())
	config, err := (&brokeredAzureProvider{mode: authz.ModeEnforce}).BuildConfig(ctx, &recipes.Configuration{
		Providers: datamodel.Providers{Azure: datamodel.ProvidersAzure{Scope: "/subscriptions/sub/resourceGroups/rg"}},
	})
	require.ErrorContains(t, err, "azurerm")
	require.Nil(t, config)
}

func TestGetBrokeredTerraformProviders(t *testing.T) {
	kubernetes := &kubernetesBroker{endpoint: credentialbroker.KubernetesEndpoint{Server: "https://target.example:6443"}}
	providers := GetBrokeredTerraformProviders(authz.ModeEnforce, &providerBroker{}, kubernetes)
	require.ElementsMatch(t, []string{AWSProviderName, AzureProviderName, KubernetesProviderName}, slices.Collect(maps.Keys(providers)))

	ctx := dataaccess.WithOperation(t.Context(), providerOperation())
	config, err := providers[AWSProviderName].BuildConfig(ctx, awsScopedConfig("us-east-1"))
	require.NoError(t, err)
	require.Equal(t, "BROKEREDACCESSKEY", config[awsAccessKeyParam])
	_, err = providers[AzureProviderName].BuildConfig(ctx, nil)
	require.Error(t, err)
	config, err = providers[KubernetesProviderName].BuildConfig(ctx, &recipes.Configuration{})
	require.NoError(t, err)
	require.Equal(t, "brokered-kube-token", config[kubernetesTokenParam])
	require.NotContains(t, config, "config_path")
	require.Len(t, kubernetes.grants, 1)
}
