// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package broker is UCP's token-only credential broker. It is the only place
// that resolves registered AWS and Azure credentials and the remote target
// kubeconfig for operation work. Each
// request is admitted by the shared assigned-caller holder check; the broker
// then issues a temporary token scoped by the execution record's environment.
//
// Authorization happens at issuance. A token stays valid until it expires even
// if the record is revoked, the lease is reclaimed or the operation finishes
// after issuance; revocation stops new tokens, not tokens already issued.
package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

const (
	// minAWSDuration is the shortest session STS issues. A token may outlive a
	// record that expires sooner.
	minAWSDuration = 15 * time.Minute

	// DefaultMaxAWSDuration is the default AWS token lifetime cap. It matches the
	// default maximum session duration of an IAM role.
	DefaultMaxAWSDuration = time.Hour
)

// AWSIssueRequest is what the broker asks the AWS issuer for. The issued token
// carries every permission of the registered identity.
type AWSIssueRequest struct {
	Region      string
	Duration    time.Duration
	SessionName string
}

// AWSIssuedToken is a temporary AWS credential and the account that issued it.
type AWSIssuedToken struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expiration      time.Time
	AccountID       string
}

// AWSIssuer issues temporary AWS credentials from the registered credential.
type AWSIssuer interface {
	Issue(ctx context.Context, request AWSIssueRequest) (AWSIssuedToken, error)
}

// Options are trusted dependencies, not caller-supplied request configuration.
type Options struct {
	// Database reads the record's environment to derive token scope.
	Database database.Client
	Reader   execution.Reader
	// Inventory checks delete-only records on the AWS plane. Nil denies
	// delete-only AWS-plane work as unavailable.
	Inventory execution.OwnedOutputGetter
	// Identity must be backed by verified authentication, such as
	// dataaccess.ContextIdentity on the internal listener.
	Identity execution.ComponentIdentity
	// AWS issues AWS tokens. Nil disables AWS issuance.
	AWS AWSIssuer
	// Azure is the registered Azure identity, such as credential.UCPCredential.
	// Nil disables Azure issuance.
	Azure azcore.TokenCredential
	// MaxAWSDuration caps AWS token lifetime. Zero uses DefaultMaxAWSDuration.
	MaxAWSDuration time.Duration

	// Authorization is the installation's authorization configuration. Its
	// control-plane namespace is never issued a Kubernetes token on the
	// control-plane cluster. TargetClusterIsDistinct is ignored: separation is
	// proven by TargetAuthorization on each issuance.
	Authorization authz.Options
	// TargetAuthorization proves whether the deployment target is a separate
	// cluster. Nil uses kubeutil.DeploymentTargetAuthorization with
	// RemoteTarget's clients. Tests may replace it.
	TargetAuthorization TargetAuthorizationFunc
	// ControlPlane issues tokens on the control-plane cluster. Nil disables it.
	ControlPlane KubernetesIssuer
	// RemoteTarget issues tokens on the remote target cluster from the
	// broker's target kubeconfig. When set it is used instead of ControlPlane.
	// It requires Enforce.
	RemoteTarget *RemoteTarget
	// MaxKubernetesDuration caps Kubernetes token lifetime. Zero uses
	// DefaultMaxKubernetesDuration.
	MaxKubernetesDuration time.Duration

	Now func() time.Time
}

// Broker issues tokens to the current holder of an operation. It has no
// authorization-mode bypass and no API that returns registered credentials.
type Broker struct {
	database    database.Client
	reader      execution.Reader
	inventory   execution.OwnedOutputGetter
	verifier    *execution.AssignedCallerVerifier
	identity    execution.ComponentIdentity
	aws         AWSIssuer
	azure       azcore.TokenCredential
	maxDuration time.Duration
	now         func() time.Time

	authz                 authz.Options
	targetAuthorization   TargetAuthorizationFunc
	controlPlane          KubernetesIssuer
	remoteTarget          *RemoteTarget
	maxKubernetesDuration time.Duration
}

var (
	_ credentialbroker.AWSTokenIssuer             = (*Broker)(nil)
	_ credentialbroker.AzureTokenIssuer           = (*Broker)(nil)
	_ credentialbroker.KubernetesTokenIssuer      = (*Broker)(nil)
	_ credentialbroker.AWSPlaneTokenIssuer        = (*Broker)(nil)
	_ credentialbroker.KubernetesNamespaceEnsurer = (*Broker)(nil)
)

// New rejects missing dependencies rather than defaulting them.
func New(options Options) (*Broker, error) {
	if options.Database == nil {
		return nil, errors.New("credential broker requires a database")
	}
	if options.Now == nil {
		return nil, errors.New("credential broker requires a clock")
	}
	if options.AWS == nil && options.Azure == nil && options.ControlPlane == nil && options.RemoteTarget == nil {
		return nil, errors.New("credential broker requires an AWS, Azure or Kubernetes issuer")
	}
	if options.RemoteTarget != nil && options.Authorization.EffectiveMode() != authz.ModeEnforce {
		return nil, errors.New("brokered remote target credentials require authorization mode enforce")
	}
	if options.MaxKubernetesDuration == 0 {
		options.MaxKubernetesDuration = DefaultMaxKubernetesDuration
	}
	if options.MaxKubernetesDuration < minKubernetesDuration {
		return nil, fmt.Errorf("credential broker Kubernetes duration must be at least %s", minKubernetesDuration)
	}
	options.Authorization.TargetClusterIsDistinct = false
	if options.TargetAuthorization == nil {
		options.TargetAuthorization = options.RemoteTarget.authorize
	}
	if options.MaxAWSDuration == 0 {
		options.MaxAWSDuration = DefaultMaxAWSDuration
	}
	if options.MaxAWSDuration < minAWSDuration {
		return nil, fmt.Errorf("credential broker AWS duration must be at least %s", minAWSDuration)
	}
	verifier, err := execution.NewAssignedCallerVerifier(options.Reader, options.Identity, options.Now)
	if err != nil {
		return nil, fmt.Errorf("create credential broker verifier: %w", err)
	}
	return &Broker{
		database: options.Database, reader: options.Reader, inventory: options.Inventory, verifier: verifier, identity: options.Identity, aws: options.AWS, azure: options.Azure,
		maxDuration: options.MaxAWSDuration, now: options.Now,
		authz: options.Authorization, targetAuthorization: options.TargetAuthorization,
		controlPlane: options.ControlPlane, remoteTarget: options.RemoteTarget,
		maxKubernetesDuration: options.MaxKubernetesDuration,
	}, nil
}

// AWSToken issues a temporary AWS credential with the registered identity's
// permissions, from the environment's account. The lifetime is
// capped at record expiry, but never below the STS minimum of 15 minutes.
func (b *Broker) AWSToken(ctx context.Context, grant credentialbroker.Grant) (*credentialbroker.AWSToken, error) {
	work, read, err := b.admit(ctx, grant)
	if err != nil {
		return nil, err
	}
	if b.aws == nil {
		return nil, deny(work, v1.CodeAuthorizationUnavailable, errors.New("AWS credential issuance is not configured"))
	}
	approval, err := b.scopedApproval(ctx, read, work)
	if err != nil {
		return nil, denyScope(work, err)
	}
	scope, err := b.awsScope(ctx, approval, read.Operation.Approval.ResourceID)
	if err != nil {
		return nil, denyScope(work, err)
	}
	return b.issueAWS(ctx, scope, read.Record.ExpiresAt, read.Operation.ID,
		func(code string, err error) error { return deny(work, code, err) })
}

// issueAWS issues a token with the registered identity's permissions and
// requires it to come from scope's account. sessionKey names the STS session;
// denied builds a denial.
func (b *Broker) issueAWS(ctx context.Context, scope awsScope, recordExpiry time.Time, sessionKey string, denied func(string, error) error) (*credentialbroker.AWSToken, error) {
	issued, err := b.aws.Issue(ctx, AWSIssueRequest{
		Region: scope.region, Duration: b.tokenDuration(recordExpiry, b.maxDuration, minAWSDuration),
		SessionName: sessionName(sessionKey),
	})
	if err != nil {
		return nil, fmt.Errorf("issue AWS token: %w", err)
	}
	if issued.AccountID != scope.account {
		return nil, denied(v1.CodeCredentialIssuanceDenied, errors.New("registered AWS credential is not in the environment account"))
	}
	if issued.AccessKeyID == "" || issued.SecretAccessKey == "" || issued.SessionToken == "" || issued.Expiration.IsZero() {
		return nil, errors.New("AWS issuer returned an incomplete token")
	}
	return &credentialbroker.AWSToken{
		AccessKeyID: issued.AccessKeyID, SecretAccessKey: issued.SecretAccessKey, SessionToken: issued.SessionToken,
		Expiration: issued.Expiration, AccountID: issued.AccountID, Region: scope.region,
	}, nil
}

// AzureToken issues an Azure Resource Manager token for the registered
// identity. Like an AWS token, it carries all of that identity's permissions;
// Entra ID sets its lifetime. Beyond the assigned-caller check, the broker
// only requires the environment to have an Azure provider; a target in another
// subscription or resource group is issued, and Azure decides access.
func (b *Broker) AzureToken(ctx context.Context, grant credentialbroker.Grant, scope string) (*credentialbroker.AzureToken, error) {
	work, read, err := b.admit(ctx, grant)
	if err != nil {
		return nil, err
	}
	if b.azure == nil {
		return nil, deny(work, v1.CodeAuthorizationUnavailable, errors.New("azure credential issuance is not configured"))
	}
	if scope != credentialbroker.AzureResourceManagerScope {
		return nil, deny(work, v1.CodeCredentialIssuanceDenied, errors.New("only the Azure Resource Manager scope is issued"))
	}
	approval, err := b.scopedApproval(ctx, read, work)
	if err != nil {
		return nil, denyScope(work, err)
	}
	if err := b.checkAzureProvider(ctx, read.Record.Approval, approval); err != nil {
		return nil, denyScope(work, err)
	}
	token, err := b.azure.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{credentialbroker.AzureResourceManagerScope}})
	if err != nil {
		return nil, fmt.Errorf("issue Azure token: %w", err)
	}
	if token.Token == "" || token.ExpiresOn.IsZero() {
		return nil, errors.New("azure issuer returned an incomplete token")
	}
	return &credentialbroker.AzureToken{Token: token.Token, ExpiresOn: token.ExpiresOn}, nil
}

// admit checks that the caller holds grant's operation.
func (b *Broker) admit(ctx context.Context, grant credentialbroker.Grant) (execution.RoutedWork, *execution.OperationRead, error) {
	work := grant.RoutedWork()
	read, err := b.verifier.VerifyAssignedCaller(ctx, grant.Envelope, grant.Attempt, work)
	return work, read, err
}

// tokenDuration caps a token at record expiry and maxDuration, but never below
// the issuer's minimum.
func (b *Broker) tokenDuration(recordExpiry time.Time, maxDuration, minDuration time.Duration) time.Duration {
	return max(min(maxDuration, recordExpiry.Sub(b.now()).Truncate(time.Second)), minDuration)
}

// sessionName is a stable, non-secret STS session name that lets CloudTrail
// entries be correlated with the operation. STS limits federated user names
// to 32 characters.
func sessionName(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return "radius-" + hex.EncodeToString(sum[:8])
}

func deny(work execution.RoutedWork, code string, cause error) error {
	return denial(work.Input.Method, work.Input.Path, code, cause)
}

// denial wraps cause in a DeniedError. A *TargetNotReadyError in cause becomes its public Detail.
func denial(action, target, code string, cause error) error {
	err := &authz.DeniedError{Code: code, Action: action, Target: target}
	if notReady := (*TargetNotReadyError)(nil); errors.As(cause, &notReady) {
		err.Detail = notReady.Public()
	}
	if cause != nil {
		return fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// errScopeUnavailable marks an environment read that failed for a reason other
// than the environment being absent.
var errScopeUnavailable = errors.New("environment unavailable")

func scopeCode(err error) string {
	if errors.Is(err, errScopeUnavailable) {
		return v1.CodeAuthorizationUnavailable
	}
	return v1.CodeCredentialIssuanceDenied
}

func denyScope(work execution.RoutedWork, err error) error {
	return deny(work, scopeCode(err), err)
}

var environmentTypes = []string{"applications.core/environments", "radius.core/environments"}

func isEnvironmentType(resourceType string) bool {
	return slices.Contains(environmentTypes, resourceType)
}
