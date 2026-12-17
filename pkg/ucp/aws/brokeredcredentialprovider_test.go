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

var testExpiry = time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)

// fakeBroker issues tokens whose access key names what they were issued for,
// and records each request.
type fakeBroker struct {
	grants []credentialbroker.Grant
	work   []credentialbroker.AWSPlaneWork
	err    error
}

func (f *fakeBroker) issue(id string) (*credentialbroker.AWSToken, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &credentialbroker.AWSToken{AccessKeyID: "ASIA-" + id, SecretAccessKey: "s", SessionToken: "t", Expiration: testExpiry}, nil
}

func (f *fakeBroker) AWSToken(_ context.Context, grant credentialbroker.Grant) (*credentialbroker.AWSToken, error) {
	f.grants = append(f.grants, grant)
	return f.issue(grant.Envelope.RecordID)
}

func (f *fakeBroker) AWSPlaneToken(_ context.Context, work credentialbroker.AWSPlaneWork) (*credentialbroker.AWSToken, error) {
	f.work = append(f.work, work)
	return f.issue(work.RecordID)
}

func brokeredCredentialsFor(id, source string) aws.Credentials {
	return aws.Credentials{AccessKeyID: "ASIA-" + id, SecretAccessKey: "s", SessionToken: "t", Source: source, CanExpire: true, Expires: testExpiry}
}

func brokerGrant() *credentialbroker.Grant {
	grant := credentialbroker.NewGrant(execution.Envelope{RecordID: "r", OperationID: "o"}, execution.Attempt{ID: "a", Generation: 1}, execution.RoutedWork{})
	return &grant
}

// fakeBinding stands in for Stack B's binding of a checked record to an
// AWS-plane request context.
type fakeBindingKey struct{}

type fakeBinding struct{}

func (fakeBinding) BoundAWSPlaneWork(ctx context.Context) (credentialbroker.AWSPlaneWork, bool) {
	work, ok := ctx.Value(fakeBindingKey{}).(credentialbroker.AWSPlaneWork)
	return work, ok
}

func bind(ctx context.Context, recordID string) context.Context {
	return context.WithValue(ctx, fakeBindingKey{}, credentialbroker.AWSPlaneWork{
		RecordID: recordID, ResourceID: "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/b",
		Action: "AWS.S3/Bucket/write",
	})
}

// countingProvider is the registered credential. The AWS plane must never call
// it in authorization mode enforce.
type countingProvider struct{ calls int }

func (p *countingProvider) Retrieve(context.Context) (aws.Credentials, error) {
	p.calls++
	return aws.Credentials{AccessKeyID: "AKIAREGISTERED", SecretAccessKey: "registered", Source: "registered"}, nil
}

func TestBrokeredCredentialProvider(t *testing.T) {
	broker := &fakeBroker{}
	provider, err := NewBrokeredCredentialProvider(broker, *brokerGrant())
	require.NoError(t, err)
	credentials, err := provider.Retrieve(t.Context())
	require.NoError(t, err)
	require.Equal(t, brokeredCredentialsFor("r", BrokeredCredentialSource), credentials)
	require.Equal(t, []credentialbroker.Grant{*brokerGrant()}, broker.grants)

	broker.err = errors.New("denied")
	_, err = provider.Retrieve(t.Context())
	require.ErrorContains(t, err, "denied")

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

// Off and DryRun keep the registered credential. Component DryRun binds no
// records, so brokering there would fail every AWS-plane call.
func TestConfigureAWSPlaneCredentialsKeepsRegistered(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		registered := &countingProvider{}
		cfg := aws.Config{Credentials: registered}
		require.NoError(t, ConfigureAWSPlaneCredentials(&cfg, mode, nil, nil))
		require.Same(t, registered, cfg.Credentials, mode)
	}
}

func TestConfigureAWSPlaneCredentialsBrokered(t *testing.T) {
	registered := &countingProvider{}
	broker := &fakeBroker{}
	cfg := aws.Config{Credentials: aws.NewCredentialsCache(registered)}
	require.NoError(t, ConfigureAWSPlaneCredentials(&cfg, authz.ModeEnforce, broker, fakeBinding{}))

	// The SDK's shared cache would hand one record's token to another
	// request, so the AWS plane provider must not be wrapped in it.
	_, cached := cfg.Credentials.(*aws.CredentialsCache)
	require.False(t, cached)

	for _, record := range []string{"record-a", "record-b"} {
		credentials, err := cfg.Credentials.Retrieve(bind(t.Context(), record))
		require.NoError(t, err)
		require.Equal(t, brokeredCredentialsFor(record, AWSPlaneCredentialSource), credentials)
	}
	require.Len(t, broker.work, 2)
	require.Equal(t, "AWS.S3/Bucket/write", broker.work[0].Action)

	_, err := cfg.Credentials.Retrieve(t.Context())
	require.ErrorIs(t, err, ErrNoBoundRecord)

	broker.err = errors.New("denied")
	_, err = cfg.Credentials.Retrieve(bind(t.Context(), "record-a"))
	require.ErrorContains(t, err, "denied")

	require.Zero(t, registered.calls)
}

func TestConfigureAWSPlaneCredentialsFailsClosed(t *testing.T) {
	for name, test := range map[string]struct {
		mode    authz.Mode
		issuer  credentialbroker.AWSPlaneTokenIssuer
		binding credentialbroker.AWSPlaneBinding
	}{
		"enforce without broker":  {mode: authz.ModeEnforce, binding: fakeBinding{}},
		"enforce without binding": {mode: authz.ModeEnforce, issuer: &fakeBroker{}},
		"unknown mode":            {mode: authz.Mode("bogus"), issuer: &fakeBroker{}, binding: fakeBinding{}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := aws.Config{Credentials: &countingProvider{}}
			require.Error(t, ConfigureAWSPlaneCredentials(&cfg, test.mode, test.issuer, test.binding))
			// A failed configuration must not leave the registered credential
			// in place for a caller that ignores the error.
			require.Nil(t, cfg.Credentials)
		})
	}
	require.Error(t, ConfigureAWSPlaneCredentials(nil, authz.ModeOff, nil, nil))
}
