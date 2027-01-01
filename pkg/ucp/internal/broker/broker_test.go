// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

const (
	holder         = "applications-rp.radius-system.svc"
	environmentID  = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/environments/env"
	applicationID  = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/applications/app"
	radiusTarget   = "/planes/radius/local/resourceGroups/team/providers/Applications.Datastores/redisCaches/cache"
	awsTarget      = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/bucket"
	awsIAMTarget   = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.IAM/Role/role"
	awsOtherTarget = "/planes/aws/aws/accounts/210987654321/regions/us-west-2/providers/AWS.S3/Bucket/bucket"
	azureTarget    = "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/acct"
	awsEnvScope    = "/planes/aws/aws/accounts/123456789012/regions/us-west-2"
	azureEnvScope  = "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/rg"
	registeredKey  = "AKIAREGISTEREDSECRET"
	registeredPass = "registered-secret-access-key"
)

// fixtureNow is every fixture's clock; fake issuers expire tokens an hour later.
var fixtureNow = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

type testIdentityKey struct{}
type contextIdentity struct{}

func (contextIdentity) VerifiedComponent(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(testIdentityKey{}).(string)
	return id, ok
}

type fakeAWSIssuer struct {
	requests []AWSIssueRequest
	token    AWSIssuedToken
	err      error
}

func (f *fakeAWSIssuer) Issue(_ context.Context, request AWSIssueRequest) (AWSIssuedToken, error) {
	f.requests = append(f.requests, request)
	return f.token, f.err
}

type fakeAzureCredential struct {
	requests []policy.TokenRequestOptions
	token    azcore.AccessToken
	err      error
}

func (f *fakeAzureCredential) GetToken(_ context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	f.requests = append(f.requests, options)
	return f.token, f.err
}

type failingDatabase struct {
	database.Client
	err error
}

func (f failingDatabase) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	return nil, f.err
}

type brokerFixture struct {
	now     time.Time
	ctx     context.Context
	db      database.Client
	store   *executionstore.Store
	execDB  database.Client
	aws     *fakeAWSIssuer
	azure   *fakeAzureCredential
	options Options
	broker  *Broker
	grant   credentialbroker.Grant
}

type fixtureConfig struct {
	target      string
	environment map[string]any
	expiresIn   time.Duration
	deleteOnly  bool
	recipe      *model.RecipeReference
	// approval edits the record's approval and work's action before the
	// record is created.
	approval func(*model.Approval, *model.RoutedWork)
	// options edits the broker options before the broker is built.
	options func(*Options)
}

func providersEnv(providers map[string]any) map[string]any {
	return map[string]any{"properties": map[string]any{"providers": providers}}
}

func awsEnv(scope string) map[string]any {
	return providersEnv(map[string]any{"aws": map[string]any{"scope": scope}})
}

func newFixture(t *testing.T, config fixtureConfig) *brokerFixture {
	t.Helper()
	config.target = cmp.Or(config.target, radiusTarget)
	config.expiresIn = cmp.Or(config.expiresIn, 2*time.Hour)
	if config.environment == nil {
		config.environment = providersEnv(map[string]any{
			"aws": map[string]any{"scope": awsEnvScope}, "azure": map[string]any{"scope": azureEnvScope},
		})
	}
	f := &brokerFixture{
		now: fixtureNow,
		ctx: context.WithValue(t.Context(), testIdentityKey{}, holder),
		db:  inmemory.NewClient(),
		aws: &fakeAWSIssuer{token: AWSIssuedToken{
			AccessKeyID: "ASIATEMPORARY", SecretAccessKey: "temporary-secret", SessionToken: "session-token",
			Expiration: fixtureNow.Add(time.Hour), AccountID: "123456789012",
		}},
		azure:  &fakeAzureCredential{token: azcore.AccessToken{Token: "arm-token", ExpiresOn: fixtureNow.Add(time.Hour)}},
		execDB: inmemory.NewClient(),
	}
	require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: environmentID}, Data: config.environment}))
	f.store = executionstore.NewStore(f.execDB, func() time.Time { return f.now })
	// Inventory owners are valid only under an active enforce epoch, which UCP starts before it serves.
	_, err := f.store.ActivateEnforce(t.Context())
	require.NoError(t, err)

	action := cmp.Or(map[string]string{
		awsTarget: "AWS.S3/Bucket/write", awsOtherTarget: "AWS.S3/Bucket/write", awsIAMTarget: "AWS.IAM/Role/write", azureTarget: "Microsoft.Storage/storageAccounts/write",
	}[config.target], "Applications.Datastores/redisCaches/write")
	method := "PUT"
	if config.deleteOnly {
		action, method = strings.TrimSuffix(action, "write")+"delete", "DELETE"
	}
	work := model.RoutedWork{ResourceID: config.target, Action: action, Input: model.Input{
		Method: method, Path: config.target, APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{}}`),
		Recipe: config.recipe,
	}}
	approval := model.Approval{
		Subject: "fixture-user", Submitter: "bicep-de.radius-system.svc",
		Application: applicationID, Environment: environmentID, TemplateDigest: "sha256:fixture",
		Actions: []string{action}, Targets: []string{config.target},
		Bounds: []model.ActionTarget{{Action: action, Target: config.target}}, Routes: []model.ActionTarget{{Action: action, Target: config.target}},
		Recipe: config.recipe,
	}
	if config.approval != nil {
		config.approval(&approval, &work)
	}
	var r recordAndETag
	if config.deleteOnly {
		// A delete-only record may delete only what its source created, so the
		// source first creates and inventories the target.
		createWork := work
		createWork.Action, createWork.Input.Method = strings.TrimSuffix(action, "delete")+"write", "PUT"
		create := approval
		create.Actions = []string{createWork.Action}
		create.Bounds = []model.ActionTarget{{Action: createWork.Action, Target: config.target}}
		create.Routes, create.Provenance = create.Bounds, &fixtureProvenance
		envelope, attempt := f.claim(t, f.createSourceRecord(t, create, config.expiresIn), createWork)
		target := strings.ToLower(config.target)
		preparation, err := f.store.PrepareCreate(t.Context(), envelope, holder, attempt, target)
		require.NoError(t, err)
		_, err = f.store.RecordOwnedOutput(t.Context(), envelope, holder, attempt, target, preparation, model.OutputScope{})
		require.NoError(t, err)

		approval.Provenance, approval.DeleteOnly = &fixtureProvenance, true
		r = f.createSourceRecord(t, approval, config.expiresIn)
	} else {
		r.record, r.etag, err = f.store.CreateRecord(t.Context(), approval, f.now.Add(config.expiresIn))
		require.NoError(t, err)
	}
	envelope, attempt := f.claim(t, r, work)
	f.grant = credentialbroker.NewGrant(envelope, attempt, work)

	f.options = Options{
		Database: f.db, Reader: f.store.Reader, Identity: contextIdentity{},
		AWS: f.aws, Azure: f.azure, MaxAWSDuration: time.Hour,
		Now: func() time.Time { return f.now },
	}
	f.rebuild(t, config.options)
	return f
}

// rebuild applies edit, if any, to the options and rebuilds the broker.
func (f *brokerFixture) rebuild(t *testing.T, edit func(*Options)) {
	t.Helper()
	if edit != nil {
		edit(&f.options)
	}
	var err error
	f.broker, err = New(f.options)
	require.NoError(t, err)
}

var fixtureProvenance = model.Provenance{
	ClusterID: "test-cluster",
	Namespace: model.NamespaceKey{Name: "team", UID: "11111111-1111-4111-8111-111111111111"},
	Source: model.ObjectKey{Group: "radapp.io", Kind: "Deployment", Namespace: "team",
		Name: "app", UID: "22222222-2222-4222-8222-222222222222"},
}

type recordAndETag struct {
	record *model.Record
	etag   string
}

func (f *brokerFixture) createSourceRecord(t *testing.T, approval model.Approval, expiresIn time.Duration) recordAndETag {
	t.Helper()
	record, etag, err := f.store.CreateSourceRecord(t.Context(), approval, sourceGeneration(t, f.store, approval), f.now.Add(expiresIn),
		func(context.Context, model.Approval) error { return nil })
	require.NoError(t, err)
	return recordAndETag{record, etag}
}

// claim creates an operation for work under r and claims it as holder.
func (f *brokerFixture) claim(t *testing.T, r recordAndETag, work model.RoutedWork) (model.Envelope, model.Attempt) {
	t.Helper()
	approval, err := model.BindInput(strings.ToLower(work.ResourceID), work.Action, holder, work.Input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), r.record.ID, r.etag, approval)
	require.NoError(t, err)
	claim, err := f.store.ClaimOperation(t.Context(), op.Envelope(), holder, work, time.Minute)
	require.NoError(t, err)
	return op.Envelope(), claim.Attempt()
}

func (f *brokerFixture) revoke(t *testing.T) {
	t.Helper()
	_, etag, err := f.store.GetRecord(t.Context(), f.grant.Envelope.RecordID)
	require.NoError(t, err)
	_, err = f.store.EndRecord(t.Context(), f.grant.Envelope.RecordID, etag, model.RecordRevoked)
	require.NoError(t, err)
}

// wantAWSToken is the token the broker returns for the fake issuer's token in region.
func (f *brokerFixture) wantAWSToken(region string) *credentialbroker.AWSToken {
	issued := f.aws.token
	return &credentialbroker.AWSToken{
		AccessKeyID: issued.AccessKeyID, SecretAccessKey: issued.SecretAccessKey, SessionToken: issued.SessionToken,
		Expiration: issued.Expiration, AccountID: issued.AccountID, Region: region,
	}
}

func denialCode(t *testing.T, err error, code string) {
	t.Helper()
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, code, denied.Code)
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	f := newRemoteFixture(t, remoteConfig{})
	for name, edit := range map[string]func(*Options){
		"database":                     func(o *Options) { o.Database = nil },
		"reader":                       func(o *Options) { o.Reader = nil },
		"identity":                     func(o *Options) { o.Identity = nil },
		"now":                          func(o *Options) { o.Now = nil },
		"issuers":                      func(o *Options) { o.AWS, o.Azure, o.ControlPlane, o.RemoteTarget = nil, nil, nil, nil },
		"short AWS duration":           func(o *Options) { o.MaxAWSDuration = 5 * time.Minute },
		"short Kubernetes duration":    func(o *Options) { o.MaxKubernetesDuration = 5 * time.Minute },
		"remote target in off mode":    func(o *Options) { o.Authorization.Mode = authz.ModeOff },
		"remote target in dryRun mode": func(o *Options) { o.Authorization.Mode = authz.ModeDryRun },
		"remote target in unset mode":  func(o *Options) { o.Authorization.Mode = "" },
	} {
		t.Run(name, func(t *testing.T) {
			options := f.options
			edit(&options)
			_, err := New(options)
			require.Error(t, err)
		})
	}

	// A caller-supplied separation claim is never trusted.
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, "")
	f.rebuild(t, func(o *Options) { o.Authorization.TargetClusterIsDistinct = true })
	_, err := f.broker.KubernetesToken(f.ctx, f.grant)
	denialCode(t, err, v1.CodeCredentialIssuanceDenied)
}

func TestAWSToken(t *testing.T) {
	for name, tc := range map[string]struct {
		config   fixtureConfig
		region   string
		duration time.Duration
	}{
		"current holder": {},
		// The token carries the registered identity's permissions, so a global
		// service such as IAM is not denied by a region or service limit.
		"AWS.S3 target":  {config: fixtureConfig{target: awsTarget}},
		"AWS.IAM target": {config: fixtureConfig{target: awsIAMTarget}},
		"Radius.Core environment shape": {
			config: fixtureConfig{environment: providersEnv(map[string]any{"aws": map[string]any{"accountId": "123456789012", "region": "eu-west-1"}})},
			region: "eu-west-1",
		},
		"AWS target in another region":       {config: fixtureConfig{target: awsTarget, environment: awsEnv("/planes/aws/aws/accounts/123456789012/regions/us-east-1")}},
		"duration capped at record expiry":   {config: fixtureConfig{expiresIn: 30 * time.Minute}, duration: 30 * time.Minute},
		"duration raised to the STS minimum": {config: fixtureConfig{expiresIn: 5 * time.Minute}, duration: minAWSDuration},
		"delete-only work uses the target":   {config: fixtureConfig{target: awsTarget, deleteOnly: true, environment: map[string]any{}}},
		// Cleanup of a cross-account resource is issued from the environment's account, as its creation was.
		"delete-only work in another account": {config: fixtureConfig{target: awsOtherTarget, deleteOnly: true}},
		"delete-only work after the environment is deleted": {config: fixtureConfig{target: awsTarget, deleteOnly: true, options: func(o *Options) {
			o.Database = failingDatabase{Client: o.Database, err: &database.ErrNotFound{ID: environmentID}}
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.config)
			region, duration := cmp.Or(tc.region, "us-west-2"), cmp.Or(tc.duration, time.Hour)
			token, err := f.broker.AWSToken(f.ctx, f.grant)
			require.NoError(t, err)
			require.Equal(t, f.wantAWSToken(region), token)
			require.Equal(t, []AWSIssueRequest{{Region: region, Duration: duration, SessionName: sessionName(f.grant.Envelope.OperationID)}}, f.aws.requests)
			require.Regexp(t, `^radius-[0-9a-f]{16}$`, f.aws.requests[0].SessionName)
		})
	}
}

func TestAWSTokenDenials(t *testing.T) {
	for name, tc := range map[string]struct {
		config        fixtureConfig
		edit          func(*brokerFixture)
		code          string // empty for an undenied failure
		reachesIssuer bool
	}{
		"environment without an AWS provider": {
			config: fixtureConfig{environment: map[string]any{"properties": map[string]any{}}},
			code:   v1.CodeCredentialIssuanceDenied,
		},
		"environment provider outside the AWS plane": {
			config: fixtureConfig{environment: awsEnv("/planes/aws/other/accounts/123456789012/regions/us-west-2")},
			code:   v1.CodeCredentialIssuanceDenied,
		},
		"malformed region": {
			config: fixtureConfig{environment: providersEnv(map[string]any{"aws": map[string]any{"accountId": "123456789012", "region": `us-west-2"}`}})},
			code:   v1.CodeCredentialIssuanceDenied,
		},
		"environment missing": {
			config: fixtureConfig{options: func(o *Options) {
				o.Database = failingDatabase{Client: o.Database, err: &database.ErrNotFound{ID: environmentID}}
			}},
			code: v1.CodeCredentialIssuanceDenied,
		},
		"environment unreadable": {
			config: fixtureConfig{options: func(o *Options) { o.Database = failingDatabase{Client: o.Database, err: errors.New("database down")} }},
			code:   v1.CodeAuthorizationUnavailable,
		},
		"AWS issuance not configured": {
			config: fixtureConfig{options: func(o *Options) { o.AWS = nil }},
			code:   v1.CodeAuthorizationUnavailable,
		},
		"token for a different account": {
			edit:          func(f *brokerFixture) { f.aws.token.AccountID = "210987654321" },
			code:          v1.CodeCredentialIssuanceDenied,
			reachesIssuer: true,
		},
		"issuer failure": {
			edit:          func(f *brokerFixture) { f.aws.err = errors.New("sts unavailable") },
			reachesIssuer: true,
		},
		// Without its environment, the target's account is the only one known.
		"delete-only work in another account after the environment is deleted": {
			config:        fixtureConfig{target: awsOtherTarget, deleteOnly: true, environment: map[string]any{}},
			code:          v1.CodeCredentialIssuanceDenied,
			reachesIssuer: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.config)
			if tc.edit != nil {
				tc.edit(f)
			}
			token, err := f.broker.AWSToken(f.ctx, f.grant)
			require.Nil(t, token)
			require.Error(t, err)
			if tc.code != "" {
				denialCode(t, err, tc.code)
			}
			require.Equal(t, tc.reachesIssuer, len(f.aws.requests) == 1)
		})
	}
}

// Every issuance path uses the shared holder check; none of these reach an issuer.
func TestHolderCheckDenials(t *testing.T) {
	cases := map[string]struct {
		edit func(*testing.T, *brokerFixture)
		code string
	}{
		"no verified identity": {
			edit: func(t *testing.T, f *brokerFixture) { f.ctx = t.Context() },
			code: v1.CodeInvalidAuthenticationInfo,
		},
		"caller is not the holder": {
			edit: func(t *testing.T, f *brokerFixture) {
				f.ctx = context.WithValue(t.Context(), testIdentityKey{}, "dynamic-rp.radius-system.svc")
			},
			code: v1.CodeOperationNotAssigned,
		},
		"stale generation": {
			edit: func(_ *testing.T, f *brokerFixture) { f.grant.Attempt.Generation++ },
			code: v1.CodeOperationNotAssigned,
		},
		"expired lease": {
			edit: func(_ *testing.T, f *brokerFixture) { f.now = f.now.Add(2 * time.Minute) },
			code: v1.CodeOperationNotAssigned,
		},
		"revoked record": {
			edit: func(t *testing.T, f *brokerFixture) { f.revoke(t) },
			code: v1.CodeExecutionRecordNotActive,
		},
		"input differs from the approval": {
			edit: func(_ *testing.T, f *brokerFixture) {
				f.grant.Work.Input.Body = []byte(`{"properties":{"changed":true}}`)
			},
			code: v1.CodeOperationInputMismatch,
		},
		"different resource": {
			edit: func(_ *testing.T, f *brokerFixture) {
				f.grant.Work.ResourceID = radiusTarget + "-other"
				f.grant.Work.Input.Path = radiusTarget + "-other"
			},
			code: v1.CodeGrantScopeExceeded,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, issue := range []func(*brokerFixture) error{
				func(f *brokerFixture) error { _, err := f.broker.AWSToken(f.ctx, f.grant); return err },
				func(f *brokerFixture) error {
					_, err := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
					return err
				},
				func(f *brokerFixture) error { _, err := f.broker.KubernetesToken(f.ctx, f.grant); return err },
			} {
				kubernetes := &fakeControlPlaneIssuer{}
				f := newFixture(t, fixtureConfig{options: func(o *Options) {
					o.Authorization, o.ControlPlane = authz.Options{Mode: authz.ModeEnforce}, kubernetes
				}})
				tc.edit(t, f)
				err := issue(f)
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
				if tc.code == v1.CodeGrantScopeExceeded {
					require.Contains(t, []string{v1.CodeGrantScopeExceeded, v1.CodeOperationInputMismatch}, denied.Code)
				} else {
					require.Equal(t, tc.code, denied.Code)
				}
				require.Empty(t, f.aws.requests)
				require.Empty(t, f.azure.requests)
				require.Empty(t, kubernetes.requests)
			}
		})
	}
}

func TestAzureToken(t *testing.T) {
	for name, environment := range map[string]map[string]any{
		"current holder": nil,
		"Radius.Core environment shape": providersEnv(map[string]any{
			"azure": map[string]any{"subscriptionId": "sub", "resourceGroupName": "rg"},
		}),
		// The token carries the registered identity's permissions, so a target in
		// another subscription or resource group is issued; Azure decides access.
		"target in another subscription":   providersEnv(map[string]any{"azure": map[string]any{"scope": "/planes/azure/azurecloud/subscriptions/other/resourceGroups/rg"}}),
		"target in another resource group": providersEnv(map[string]any{"azure": map[string]any{"scope": "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/other"}}),
	} {
		t.Run(name, func(t *testing.T) {
			target := azureTarget
			if environment == nil {
				target = radiusTarget
			}
			f := newFixture(t, fixtureConfig{target: target, environment: environment})
			token, err := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
			require.NoError(t, err)
			require.Equal(t, &credentialbroker.AzureToken{Token: "arm-token", ExpiresOn: f.now.Add(time.Hour)}, token)
			require.Equal(t, []policy.TokenRequestOptions{{Scopes: []string{credentialbroker.AzureResourceManagerScope}}}, f.azure.requests)
		})
	}

	for name, tc := range map[string]struct {
		config fixtureConfig
		scope  string
		err    error
		code   string // empty for an undenied failure
	}{
		"other scope":                           {scope: "https://vault.azure.net/.default", code: v1.CodeCredentialIssuanceDenied},
		"environment without an Azure provider": {config: fixtureConfig{environment: awsEnv(awsEnvScope)}, code: v1.CodeCredentialIssuanceDenied},
		"credential failure":                    {err: errors.New("entra unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.config)
			f.azure.err = tc.err
			token, err := f.broker.AzureToken(f.ctx, f.grant, cmp.Or(tc.scope, credentialbroker.AzureResourceManagerScope))
			require.Nil(t, token)
			require.Error(t, err)
			if tc.code != "" {
				denialCode(t, err, tc.code)
				require.Empty(t, f.azure.requests)
			}
		})
	}
}

// TestAzureTokenUnsavedEnvironment checks that the registered Azure identity is
// issued for an environment the record's own deployment writes with an Azure
// provider when the engine asks before that write is saved, and that any other
// unsaved environment is denied.
func TestAzureTokenUnsavedEnvironment(t *testing.T) {
	planned := func(environments ...string) fixtureConfig {
		return fixtureConfig{target: azureTarget, approval: func(a *model.Approval, _ *model.RoutedWork) {
			a.PlannedAzureEnvironments = environments
		}}
	}
	t.Run("issues for a planned Azure environment", func(t *testing.T) {
		f := newFixture(t, planned(environmentID))
		require.NoError(t, f.db.Delete(t.Context(), environmentID))
		token, err := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
		require.NoError(t, err)
		require.Equal(t, "arm-token", token.Token)
		require.Len(t, f.azure.requests, 1)
	})
	t.Run("a saved environment's providers decide", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{target: azureTarget, environment: awsEnv(awsEnvScope), approval: planned(environmentID).approval})
		_, err := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
		denialCode(t, err, v1.CodeCredentialIssuanceDenied)
		require.ErrorContains(t, err, "no Azure provider")
		require.Empty(t, f.azure.requests)
	})
	t.Run("denies an unsaved environment the deployment does not write with Azure", func(t *testing.T) {
		f := newFixture(t, planned())
		require.NoError(t, f.db.Delete(t.Context(), environmentID))
		_, err := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
		denialCode(t, err, v1.CodeCredentialIssuanceDenied)
		require.ErrorContains(t, err, "environment not found")
		require.Empty(t, f.azure.requests)
	})
}

// TestAzureTokenNoEnvironment checks that a deployment planning no cloud work
// gets the Azure credential the engine reads its providerConfig scope's
// metadata with under the deployment's own operation, whatever its one
// environment declares, and that cloud work or a resource's work, such as a
// recipe's, still requires an environment with an Azure provider.
func TestAzureTokenNoEnvironment(t *testing.T) {
	const deploymentTarget = "/planes/radius/local/resourceGroups/team/providers/Microsoft.Resources/deployments/d"
	// deploymentWork plans target and makes the grant's work the deployment's
	// own operation, which the engine holds while it plans.
	deploymentWork := func(target string, environment map[string]any, noEnvironment bool) fixtureConfig {
		return fixtureConfig{target: target, environment: environment, approval: func(a *model.Approval, w *model.RoutedWork) {
			if noEnvironment {
				a.Application, a.Environment, a.Applications, a.Environments = "", "", nil, nil
			}
			bound := model.ActionTarget{Action: model.NestedDeploymentAction, Target: strings.ToLower(deploymentTarget)}
			a.Actions = append(a.Actions, bound.Action)
			a.Targets = append(a.Targets, bound.Target)
			a.Bounds, a.Routes = append(a.Bounds, bound), append(a.Routes, bound)
			w.ResourceID, w.Action, w.Input.Path = deploymentTarget, model.NestedDeploymentAction, deploymentTarget
		}}
	}
	issued := func(t *testing.T, f *brokerFixture) {
		token, err := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
		require.NoError(t, err)
		require.Equal(t, "arm-token", token.Token)
		require.Len(t, f.azure.requests, 1)
	}
	denied := func(t *testing.T, f *brokerFixture) {
		_, err := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
		denialCode(t, err, v1.CodeCredentialIssuanceDenied)
		require.Empty(t, f.azure.requests)
	}
	t.Run("issues for a deployment without an environment or cloud work", func(t *testing.T) {
		issued(t, newFixture(t, deploymentWork(radiusTarget, nil, true)))
	})
	t.Run("denies a deployment without an environment with cloud work", func(t *testing.T) {
		denied(t, newFixture(t, deploymentWork(azureTarget, nil, true)))
	})
	// The CLI sends the workspace environment's Azure scope even when the
	// deployment's own environment has no Azure provider or is not saved yet.
	t.Run("issues for an environment without Azure and no cloud work", func(t *testing.T) {
		issued(t, newFixture(t, deploymentWork(radiusTarget, awsEnv(awsEnvScope), false)))
	})
	t.Run("issues for an unsaved environment and no cloud work", func(t *testing.T) {
		f := newFixture(t, deploymentWork(radiusTarget, nil, false))
		require.NoError(t, f.db.Delete(t.Context(), environmentID))
		issued(t, f)
	})
	// A deployment with an AWS environment approves credential use on the AWS
	// plane; that is a catalog permission, not cloud work.
	t.Run("issues for an environment without Azure and only credential use", func(t *testing.T) {
		config := deploymentWork(radiusTarget, awsEnv(awsEnvScope), false)
		plan := config.approval
		config.approval = func(a *model.Approval, w *model.RoutedWork) {
			plan(a, w)
			use := model.ActionTarget{Action: "System.AWS/credentials/use/action", Target: "/planes/aws/aws"}
			a.Actions = append(a.Actions, use.Action)
			a.Targets = append(a.Targets, use.Target)
			a.Bounds = append(a.Bounds, use)
		}
		issued(t, newFixture(t, config))
	})
	t.Run("denies an environment without Azure with cloud work", func(t *testing.T) {
		denied(t, newFixture(t, deploymentWork(azureTarget, awsEnv(awsEnvScope), false)))
	})
	// A resource's work item, such as a recipe a provider runs, uses the
	// credential to deploy, so its environment must declare Azure.
	t.Run("denies a resource's work in an environment without Azure", func(t *testing.T) {
		denied(t, newFixture(t, fixtureConfig{target: radiusTarget, environment: awsEnv(awsEnvScope)}))
	})
	t.Run("denies a resource's work without an environment", func(t *testing.T) {
		denied(t, newFixture(t, fixtureConfig{target: radiusTarget, approval: func(a *model.Approval, _ *model.RoutedWork) {
			a.Application, a.Environment, a.Applications, a.Environments = "", "", nil, nil
		}}))
	})
}

// useDirect replaces f's grant with one for a direct record, which names no
// environment or application, that routes method on radiusTarget with body.
// stored, if non-nil, is saved as the target's resource.
func (f *brokerFixture) useDirect(t *testing.T, method, body string, stored map[string]any) {
	t.Helper()
	if stored != nil {
		require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: radiusTarget}, Data: stored}))
	}
	action := "Applications.Datastores/redisCaches/write"
	if method == http.MethodDelete {
		action = "Applications.Datastores/redisCaches/delete"
	}
	target := strings.ToLower(radiusTarget)
	bound := []model.ActionTarget{{Action: action, Target: target}}
	approval := model.Approval{
		Subject: "fixture-user", Submitter: holder, Direct: true,
		Actions: []string{action}, Targets: []string{target}, Bounds: bound, Routes: bound,
	}
	record, etag, err := f.store.CreateRecord(t.Context(), approval, f.now.Add(time.Hour))
	require.NoError(t, err)
	work := model.RoutedWork{ResourceID: radiusTarget, Action: action, Input: model.Input{
		Method: method, Path: radiusTarget, APIVersion: "2023-10-01-preview", Body: []byte(body),
	}}
	envelope, attempt := f.claim(t, recordAndETag{record, etag}, work)
	f.grant = credentialbroker.NewGrant(envelope, attempt, work)
}

func references(environment, application string) map[string]any {
	properties := map[string]any{}
	if environment != "" {
		properties["environment"] = environment
	}
	if application != "" {
		properties["application"] = application
	}
	return map[string]any{"properties": properties}
}

// TestDirectRecordScope checks that a direct record, which names no
// environment, is scoped by its checked body or its stored target.
func TestDirectRecordScope(t *testing.T) {
	const otherEnvironment = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/environments/other"
	refs := func(environment, application string) string {
		raw, err := json.Marshal(references(environment, application))
		if err != nil {
			panic(err)
		}
		return string(raw)
	}
	for name, tc := range map[string]struct {
		method, body string
		stored       map[string]any
		application  map[string]any
		code         string
	}{
		"put naming the environment":           {method: http.MethodPut, body: refs(environmentID, "")},
		"put naming only the application":      {method: http.MethodPut, body: refs("", applicationID), application: references(environmentID, "")},
		"patch without references uses stored": {method: http.MethodPatch, body: `{"properties":{"port":1}}`, stored: references(environmentID, "")},
		"delete uses the stored target":        {method: http.MethodDelete, stored: references(environmentID, applicationID), application: references(environmentID, "")},
		"put naming no environment":            {method: http.MethodPut, body: `{"properties":{}}`, stored: references(environmentID, ""), code: v1.CodeCredentialIssuanceDenied},
		"delete of a missing target":           {method: http.MethodDelete, code: v1.CodeCredentialIssuanceDenied},
		"application in another environment": {
			method: http.MethodPut, body: refs(environmentID, applicationID), application: references(otherEnvironment, ""),
			code: v1.CodeCredentialIssuanceDenied,
		},
		"missing application": {method: http.MethodPut, body: refs("", applicationID), code: v1.CodeCredentialIssuanceDenied},
		"environment without providers": {
			method: http.MethodPut, body: refs(otherEnvironment, ""), code: v1.CodeCredentialIssuanceDenied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, fixtureConfig{})
			if tc.application != nil {
				require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: applicationID}, Data: tc.application}))
			}
			f.useDirect(t, tc.method, tc.body, tc.stored)
			aws, awsErr := f.broker.AWSToken(f.ctx, f.grant)
			azure, azureErr := f.broker.AzureToken(f.ctx, f.grant, credentialbroker.AzureResourceManagerScope)
			if tc.code != "" {
				require.Nil(t, aws)
				require.Nil(t, azure)
				denialCode(t, awsErr, tc.code)
				denialCode(t, azureErr, tc.code)
				require.Empty(t, f.aws.requests)
				require.Empty(t, f.azure.requests)
				return
			}
			require.NoError(t, awsErr)
			require.Equal(t, f.wantAWSToken("us-west-2"), aws)
			require.NoError(t, azureErr)
			require.Equal(t, "arm-token", azure.Token)
		})
	}
}

func TestAWSScopeParsingRejectsUnicodeFoldedPlane(t *testing.T) {
	_, ok := parseAWSTarget("/planes/AWS/aws/accounts/1/regions/us-east-1/providers/AWS.S3/Bucket/b")
	require.True(t, ok)
	_, ok = parseAWSTarget("/planes/awſ/aws/accounts/1/regions/us-east-1/providers/AWS.S3/Bucket/b")
	require.False(t, ok)
	_, err := parseAWSScope("/planes/AWS/AWS/accounts/1/regions/us-east-1")
	require.NoError(t, err)
	_, err = parseAWSScope("/planes/awſ/awſ/accounts/1/regions/us-east-1")
	require.Error(t, err)
}

// sourceGeneration returns the policy generation a source record for a must
// carry: the current one (advanced to 1 if unset) when a is policy-bound, else 0.
func sourceGeneration(t *testing.T, store *executionstore.Store, a model.Approval) uint64 {
	t.Helper()
	if !model.PolicyBound(a) {
		return 0
	}
	current, err := store.PolicyGeneration(t.Context())
	require.NoError(t, err)
	if current == 0 {
		current, err = store.AdvancePolicyGeneration(t.Context(), 1)
		require.NoError(t, err)
	}
	return current
}
