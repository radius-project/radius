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

// AWSPlaneCredentialSource identifies credentials the credential broker issued
// for a request to UCP's AWS plane.
const AWSPlaneCredentialSource = "radiusbroker-awsplane"

// ErrNoBoundRecord means an AWS-plane call has no execution record bound to
// its context, so the broker cannot issue credentials for it.
var ErrNoBoundRecord = errors.New("no execution record is bound to the AWS plane request")

// AWSPlaneCredentialProvider gets a broker token for the execution record bound
// to each call's context. It is not cached: the AWS SDK's CredentialsCache is
// shared by every request and ignores the context, so it would reuse one
// record's token for another record's request. Each SDK call is therefore a
// new broker request that repeats the record check.
type AWSPlaneCredentialProvider struct {
	issuer  credentialbroker.AWSPlaneTokenIssuer
	binding credentialbroker.AWSPlaneBinding
}

var _ aws.CredentialsProvider = (*AWSPlaneCredentialProvider)(nil)

// Retrieve fails with ErrNoBoundRecord when no record is bound. It never falls
// back to the registered credential.
func (p *AWSPlaneCredentialProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	work, ok := p.binding.BoundAWSPlaneWork(ctx)
	if !ok {
		return aws.Credentials{}, ErrNoBoundRecord
	}
	token, err := p.issuer.AWSPlaneToken(ctx, work)
	return brokeredCredentials(token, err, AWSPlaneCredentialSource, "brokered AWS plane credentials")
}

// ConfigureAWSPlaneCredentials sets the credentials UCP's AWS plane clients
// use. Call it after config.LoadDefaultConfig and before creating clients from
// cfg. Off and DryRun leave cfg's registered credential unchanged: component
// DryRun binds no execution records, so brokering there would fail every call.
// Enforce replaces it with an uncached AWSPlaneCredentialProvider and requires
// both issuer and binding. On error cfg.Credentials is cleared, so a caller that
// ignores the error cannot use the registered credential.
func ConfigureAWSPlaneCredentials(cfg *aws.Config, mode authz.Mode, issuer credentialbroker.AWSPlaneTokenIssuer, binding credentialbroker.AWSPlaneBinding) error {
	if cfg == nil {
		return errors.New("AWS plane credentials require an AWS config")
	}
	switch mode {
	case authz.ModeOff, authz.ModeDryRun:
		return nil
	case authz.ModeEnforce:
		if issuer == nil || binding == nil {
			cfg.Credentials = nil
			return fmt.Errorf("authorization mode %s requires the credential broker and an execution record binding for the AWS plane", mode)
		}
		cfg.Credentials = &AWSPlaneCredentialProvider{issuer: issuer, binding: binding}
		return nil
	default:
		cfg.Credentials = nil
		return fmt.Errorf("unknown authorization mode %q", mode)
	}
}
