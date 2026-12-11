// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package aws

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
)

type fakeBroker struct {
	grants []credentialbroker.Grant
	token  *credentialbroker.AWSToken
	err    error
}

func (f *fakeBroker) AWSToken(_ context.Context, grant credentialbroker.Grant) (*credentialbroker.AWSToken, error) {
	f.grants = append(f.grants, grant)
	return f.token, f.err
}

func brokerGrant() *credentialbroker.Grant {
	grant := credentialbroker.NewGrant(execution.Envelope{RecordID: "r", OperationID: "o"}, execution.Attempt{ID: "a", Generation: 1}, execution.RoutedWork{})
	return &grant
}

func TestBrokeredCredentialProvider(t *testing.T) {
	expires := time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)
	broker := &fakeBroker{token: &credentialbroker.AWSToken{AccessKeyID: "ASIA", SecretAccessKey: "s", SessionToken: "t", Expiration: expires}}
	provider, err := NewBrokeredCredentialProvider(broker, *brokerGrant())
	require.NoError(t, err)
	credentials, err := provider.Retrieve(t.Context())
	require.NoError(t, err)
	require.Equal(t, aws.Credentials{
		AccessKeyID: "ASIA", SecretAccessKey: "s", SessionToken: "t", Source: BrokeredCredentialSource,
		CanExpire: true, Expires: expires,
	}, credentials)
	require.Equal(t, []credentialbroker.Grant{*brokerGrant()}, broker.grants)

	broker.err = errors.New("denied")
	_, err = provider.Retrieve(t.Context())
	require.Error(t, err)

	_, err = NewBrokeredCredentialProvider(nil, *brokerGrant())
	require.Error(t, err)
}

func TestCredentialsProviderForMode(t *testing.T) {
	registered := aws.AnonymousCredentials{}
	broker := &fakeBroker{}

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		provider, err := CredentialsProviderForMode(mode, registered, broker, brokerGrant())
		require.NoError(t, err)
		require.Equal(t, registered, provider, "%s must keep the registered credential", mode)

		_, err = CredentialsProviderForMode(mode, nil, nil, nil)
		require.Error(t, err)
	}

	provider, err := CredentialsProviderForMode(authz.ModeEnforce, registered, broker, brokerGrant())
	require.NoError(t, err)
	require.IsType(t, &BrokeredCredentialProvider{}, provider)

	_, err = CredentialsProviderForMode(authz.ModeEnforce, registered, broker, nil)
	require.Error(t, err, "no grant must not fall back to registered credentials")
	_, err = CredentialsProviderForMode(authz.ModeEnforce, registered, nil, brokerGrant())
	require.Error(t, err)
	_, err = CredentialsProviderForMode(authz.Mode("Other"), registered, broker, brokerGrant())
	require.Error(t, err)
}
