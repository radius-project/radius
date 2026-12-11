// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	ucpaws "github.com/radius-project/radius/pkg/ucp/aws"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
)

// federationSessionPolicy allows every action on every resource.
// GetFederationToken grants nothing without a session policy, and a session's
// permissions are the intersection of the IAM user's and the policy's, so this
// policy leaves the IAM user's permissions, less the IAM and STS operations AWS
// denies to every federation token.
const federationSessionPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["*"],"Resource":"*"}]}`

// STSClient is the subset of the STS API the issuer calls.
type STSClient interface {
	GetFederationToken(ctx context.Context, input *sts.GetFederationTokenInput, optFns ...func(*sts.Options)) (*sts.GetFederationTokenOutput, error)
	AssumeRoleWithWebIdentity(ctx context.Context, input *sts.AssumeRoleWithWebIdentityInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error)
}

// STSIssuerOptions configures the registered-credential AWS issuer.
type STSIssuerOptions struct {
	// Provider reads the registered AWS credential from UCP credential storage.
	Provider sdk_cred.CredentialProvider[sdk_cred.AWSCredential]
	// NewClient creates an STS client signed with credentials, or unsigned when
	// credentials is nil. Nil uses the global STS endpoint.
	NewClient func(credentials aws.CredentialsProvider) STSClient
	// TokenFile is the projected service account token for IRSA. Empty uses the
	// EKS default.
	TokenFile string
}

// STSIssuer issues AWS tokens from the registered UCP AWS credential. An access
// key credential must be an IAM user's, because GetFederationToken rejects
// role and root credentials. AWS also blocks IAM API calls and every STS call
// except GetCallerIdentity from a federation token, whatever its policy, so an
// access key token cannot manage IAM resources or assume roles. An IRSA
// credential assumes its role with no session policy and has neither limit.
// Otherwise the token carries the registered identity's permissions.
// Registered secrets never leave this type.
type STSIssuer struct {
	provider  sdk_cred.CredentialProvider[sdk_cred.AWSCredential]
	newClient func(aws.CredentialsProvider) STSClient
	tokenFile string
}

var _ AWSIssuer = (*STSIssuer)(nil)

// NewSTSIssuer rejects a missing credential provider.
func NewSTSIssuer(options STSIssuerOptions) (*STSIssuer, error) {
	if options.Provider == nil {
		return nil, errors.New("STS issuer requires a credential provider")
	}
	if options.NewClient == nil {
		options.NewClient = func(credentials aws.CredentialsProvider) STSClient {
			return sts.New(sts.Options{Region: "us-east-1", Credentials: credentials})
		}
	}
	if options.TokenFile == "" {
		options.TokenFile = ucpaws.TokenFilePath
	}
	return &STSIssuer{provider: options.Provider, newClient: options.NewClient, tokenFile: options.TokenFile}, nil
}

// Issue reads the registered credential on every call, so a rotated
// credential is used for the next token.
func (i *STSIssuer) Issue(ctx context.Context, request AWSIssueRequest) (AWSIssuedToken, error) {
	registered, err := i.provider.Fetch(ctx, sdk_cred.AWSPublic, "default")
	if err != nil {
		return AWSIssuedToken{}, fmt.Errorf("read registered AWS credential: %w", err)
	}
	if registered == nil {
		return AWSIssuedToken{}, errors.New("registered AWS credential is empty")
	}
	duration := aws.Int32(int32(request.Duration / time.Second))
	switch registered.Kind {
	case sdk_cred.AWSAccessKeyCredentialKind:
		key := registered.AccessKeyCredential
		if key == nil || key.AccessKeyID == "" || key.SecretAccessKey == "" {
			return AWSIssuedToken{}, errors.New("registered AWS access key is empty")
		}
		static := credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretAccessKey, "")
		out, err := i.newClient(static).GetFederationToken(ctx, &sts.GetFederationTokenInput{
			Name: aws.String(request.SessionName), Policy: aws.String(federationSessionPolicy), DurationSeconds: duration,
		})
		if err != nil {
			return AWSIssuedToken{}, fmt.Errorf("get federation token: %w", err)
		}
		if out.FederatedUser == nil {
			return AWSIssuedToken{}, errors.New("federation token has no user")
		}
		return issuedToken(out.Credentials, out.FederatedUser.Arn)
	case sdk_cred.AWSIRSACredentialKind:
		irsa := registered.IRSACredential
		if irsa == nil || irsa.RoleARN == "" {
			return AWSIssuedToken{}, errors.New("registered AWS IRSA role is empty")
		}
		token, err := os.ReadFile(i.tokenFile)
		if err != nil {
			return AWSIssuedToken{}, fmt.Errorf("read web identity token: %w", err)
		}
		out, err := i.newClient(nil).AssumeRoleWithWebIdentity(ctx, &sts.AssumeRoleWithWebIdentityInput{
			RoleArn: aws.String(irsa.RoleARN), RoleSessionName: aws.String(request.SessionName),
			WebIdentityToken: aws.String(strings.TrimSpace(string(token))),
			DurationSeconds:  duration,
		})
		if err != nil {
			return AWSIssuedToken{}, fmt.Errorf("assume role with web identity: %w", err)
		}
		if out.AssumedRoleUser == nil {
			return AWSIssuedToken{}, errors.New("assumed role has no user")
		}
		return issuedToken(out.Credentials, out.AssumedRoleUser.Arn)
	default:
		return AWSIssuedToken{}, fmt.Errorf("unsupported AWS credential kind %q", registered.Kind)
	}
}

func issuedToken(c *ststypes.Credentials, principal *string) (AWSIssuedToken, error) {
	if c == nil || c.AccessKeyId == nil || c.SecretAccessKey == nil || c.SessionToken == nil || c.Expiration == nil {
		return AWSIssuedToken{}, errors.New("STS returned incomplete credentials")
	}
	parsed, err := arn.Parse(aws.ToString(principal))
	if err != nil {
		return AWSIssuedToken{}, fmt.Errorf("parse STS principal: %w", err)
	}
	return AWSIssuedToken{
		AccessKeyID: *c.AccessKeyId, SecretAccessKey: *c.SecretAccessKey, SessionToken: *c.SessionToken,
		Expiration: *c.Expiration, AccountID: parsed.AccountID,
	}, nil
}
