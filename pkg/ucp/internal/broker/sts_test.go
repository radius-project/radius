// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/stretchr/testify/require"
)

type fakeCredentialProvider struct {
	credential *sdk_cred.AWSCredential
	err        error
}

func (f fakeCredentialProvider) Fetch(_ context.Context, plane, name string) (*sdk_cred.AWSCredential, error) {
	if plane != sdk_cred.AWSPublic || name != "default" {
		return nil, errors.New("unexpected credential")
	}
	return f.credential, f.err
}

type fakeSTS struct {
	credentials aws.CredentialsProvider
	federation  *sts.GetFederationTokenInput
	webIdentity *sts.AssumeRoleWithWebIdentityInput
}

func (f *fakeSTS) GetFederationToken(_ context.Context, input *sts.GetFederationTokenInput, _ ...func(*sts.Options)) (*sts.GetFederationTokenOutput, error) {
	f.federation = input
	return &sts.GetFederationTokenOutput{
		Credentials:   stsCredentials(),
		FederatedUser: &ststypes.FederatedUser{Arn: aws.String("arn:aws:sts::123456789012:federated-user/" + *input.Name)},
	}, nil
}

func (f *fakeSTS) AssumeRoleWithWebIdentity(_ context.Context, input *sts.AssumeRoleWithWebIdentityInput, _ ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	f.webIdentity = input
	return &sts.AssumeRoleWithWebIdentityOutput{
		Credentials:     stsCredentials(),
		AssumedRoleUser: &ststypes.AssumedRoleUser{Arn: aws.String("arn:aws:sts::123456789012:assumed-role/radius/" + *input.RoleSessionName)},
	}, nil
}

func stsCredentials() *ststypes.Credentials {
	return &ststypes.Credentials{
		AccessKeyId: aws.String("ASIATEMPORARY"), SecretAccessKey: aws.String("temporary-secret"),
		SessionToken: aws.String("session-token"), Expiration: aws.Time(fixtureNow.Add(time.Hour)),
	}
}

func newSTSIssuer(t *testing.T, provider fakeCredentialProvider, tokenFile string) (*STSIssuer, *fakeSTS) {
	t.Helper()
	client := &fakeSTS{}
	issuer, err := NewSTSIssuer(STSIssuerOptions{
		Provider:  provider,
		NewClient: func(credentials aws.CredentialsProvider) STSClient { client.credentials = credentials; return client },
		TokenFile: tokenFile,
	})
	require.NoError(t, err)
	return issuer, client
}

func TestSTSIssuer(t *testing.T) {
	request := AWSIssueRequest{Region: "us-west-2", Duration: 30 * time.Minute, SessionName: "radius-0123456789abcdef"}
	want := AWSIssuedToken{
		AccessKeyID: "ASIATEMPORARY", SecretAccessKey: "temporary-secret", SessionToken: "session-token",
		Expiration: fixtureNow.Add(time.Hour), AccountID: "123456789012",
	}

	t.Run("access key federates with an allow-all session policy", func(t *testing.T) {
		issuer, client := newSTSIssuer(t, fakeCredentialProvider{credential: &sdk_cred.AWSCredential{
			Kind:                sdk_cred.AWSAccessKeyCredentialKind,
			AccessKeyCredential: &sdk_cred.AWSAccessKeyCredential{AccessKeyID: registeredKey, SecretAccessKey: registeredPass},
		}}, "")
		token, err := issuer.Issue(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, want, token)
		// GetFederationToken grants nothing without a policy. Allowing every
		// action leaves the session with exactly the IAM user's permissions.
		require.JSONEq(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["*"],"Resource":"*"}]}`, aws.ToString(client.federation.Policy))
		require.Equal(t, int32(1800), *client.federation.DurationSeconds)
		require.Equal(t, request.SessionName, *client.federation.Name)
		registered, err := client.credentials.Retrieve(t.Context())
		require.NoError(t, err)
		require.Equal(t, registeredKey, registered.AccessKeyID)
	})

	t.Run("IRSA assumes the role with no session policy", func(t *testing.T) {
		tokenFile := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(tokenFile, []byte("projected-token\n"), 0o600))
		issuer, client := newSTSIssuer(t, fakeCredentialProvider{credential: &sdk_cred.AWSCredential{
			Kind: sdk_cred.AWSIRSACredentialKind, IRSACredential: &sdk_cred.AWSIRSACredential{RoleARN: "arn:aws:iam::123456789012:role/radius"},
		}}, tokenFile)
		token, err := issuer.Issue(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, want, token)
		require.Equal(t, "projected-token", *client.webIdentity.WebIdentityToken)
		require.Nil(t, client.webIdentity.Policy)
		require.Equal(t, int32(1800), *client.webIdentity.DurationSeconds)
		require.Equal(t, "arn:aws:iam::123456789012:role/radius", *client.webIdentity.RoleArn)
		require.Equal(t, request.SessionName, *client.webIdentity.RoleSessionName)
		require.Nil(t, client.credentials)
	})

	for name, provider := range map[string]fakeCredentialProvider{
		"fetch failure":  {err: errors.New("secret store down")},
		"unknown kind":   {credential: &sdk_cred.AWSCredential{Kind: "Other"}},
		"empty key":      {credential: &sdk_cred.AWSCredential{Kind: sdk_cred.AWSAccessKeyCredentialKind}},
		"empty role ARN": {credential: &sdk_cred.AWSCredential{Kind: sdk_cred.AWSIRSACredentialKind}},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, _ := newSTSIssuer(t, provider, "")
			_, err := issuer.Issue(t.Context(), request)
			require.Error(t, err)
		})
	}
}
