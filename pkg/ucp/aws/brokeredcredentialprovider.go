// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package aws

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

// BrokeredCredentialSource identifies credentials issued by the UCP credential
// broker for one operation attempt.
const BrokeredCredentialSource = "radiusbroker"

// BrokeredCredentialProvider retrieves temporary AWS credentials from the
// credential broker for one operation attempt. Wrap it in aws.CredentialsCache
// so a token is reused until shortly before it expires; each refresh is a new
// broker request that repeats the holder check.
type BrokeredCredentialProvider struct {
	issuer credentialbroker.AWSTokenIssuer
	grant  credentialbroker.Grant
}

var _ aws.CredentialsProvider = (*BrokeredCredentialProvider)(nil)

// NewBrokeredCredentialProvider binds issuer to grant's operation attempt.
func NewBrokeredCredentialProvider(issuer credentialbroker.AWSTokenIssuer, grant credentialbroker.Grant) (*BrokeredCredentialProvider, error) {
	if issuer == nil {
		return nil, errors.New("brokered AWS credentials require a broker")
	}
	return &BrokeredCredentialProvider{issuer: issuer, grant: grant}, nil
}

// Retrieve requests a token for the bound attempt.
func (p *BrokeredCredentialProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	token, err := p.issuer.AWSToken(ctx, p.grant)
	return brokeredCredentials(token, err, BrokeredCredentialSource, "brokered AWS credentials")
}

// brokeredCredentials converts a broker token into expiring AWS credentials.
func brokeredCredentials(token *credentialbroker.AWSToken, err error, source, what string) (aws.Credentials, error) {
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("retrieve %s: %w", what, err)
	}
	return aws.Credentials{
		AccessKeyID: token.AccessKeyID, SecretAccessKey: token.SecretAccessKey, SessionToken: token.SessionToken,
		Source: source, CanExpire: true, Expires: token.Expiration,
	}, nil
}

// CredentialsProviderForMode selects how operation work gets AWS credentials.
// Off and DryRun keep the registered credential: DryRun binds no execution
// records, so it never holds a grant. Enforce uses the broker and fails when
// there is no broker or grant; it never falls back to the registered
// credential.
func CredentialsProviderForMode(mode authz.Mode, registered aws.CredentialsProvider, issuer credentialbroker.AWSTokenIssuer, grant *credentialbroker.Grant) (aws.CredentialsProvider, error) {
	switch mode {
	case authz.ModeOff, authz.ModeDryRun:
		if registered == nil {
			return nil, fmt.Errorf("authorization mode %s requires the registered AWS credential", mode)
		}
		return registered, nil
	case authz.ModeEnforce:
		if grant == nil {
			return nil, fmt.Errorf("authorization mode %s requires an operation grant for AWS credentials", mode)
		}
		return NewBrokeredCredentialProvider(issuer, *grant)
	default:
		return nil, fmt.Errorf("unknown authorization mode %q", mode)
	}
}
