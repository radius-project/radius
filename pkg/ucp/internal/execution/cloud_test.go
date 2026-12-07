// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

const (
	cloudAWSScope   = "/planes/aws/aws/accounts/123456789012/regions/us-east-1"
	cloudAzureScope = "/planes/azure/azure/subscriptions/sub/resourceGroups/rg"
)

func TestCloudPair(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		want               authorization.Check
	}{
		{"aws read", http.MethodGet, cloudAWSScope + "/providers/AWS.S3/Bucket/B1",
			authorization.Check{Permission: "aws.s3/bucket/read", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1"}},
		{"aws write", http.MethodPut, cloudAWSScope + "/providers/AWS.S3/Bucket/b1",
			authorization.Check{Permission: "aws.s3/bucket/write", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1"}},
		{"aws read by identifier", http.MethodPost, cloudAWSScope + "/providers/AWS.EC2/VPC/:get",
			authorization.Check{Permission: "aws.ec2/vpc/read", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.ec2/vpc"}},
		{"azure write", http.MethodPut, cloudAzureScope + "/providers/Microsoft.Storage/storageAccounts/sa",
			authorization.Check{Permission: "microsoft.storage/storageaccounts/write", Target: "/planes/azure/azure/subscriptions/sub/resourcegroups/rg/providers/microsoft.storage/storageaccounts/sa"}},
		{"azure action", http.MethodPost, cloudAzureScope + "/providers/Microsoft.Storage/storageAccounts/sa/listKeys",
			authorization.Check{Permission: "microsoft.storage/storageaccounts/listkeys/action", Target: "/planes/azure/azure/subscriptions/sub/resourcegroups/rg/providers/microsoft.storage/storageaccounts/sa"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cloudPair(Route{Method: tc.method, Path: tc.path})
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.NoError(t, validCloudCheck(got))
		})
	}
	for _, tc := range []struct{ name, method, path string }{
		{"aws list", http.MethodGet, cloudAWSScope + "/providers/AWS.S3/Bucket"},
		{"aws post", http.MethodPost, cloudAWSScope + "/providers/AWS.S3/Bucket/b1"},
		{"aws lookup of resource", http.MethodPost, cloudAWSScope + "/providers/AWS.S3/Bucket/b1/:get"},
		{"aws patch", http.MethodPatch, cloudAWSScope + "/providers/AWS.S3/Bucket/b1"},
		{"aws global", http.MethodGet, "/planes/aws/aws/accounts/123456789012/providers/AWS.S3/Bucket/b1"},
		{"azure list", http.MethodGet, cloudAzureScope + "/providers/Microsoft.Storage/storageAccounts"},
		{"azure tenant", http.MethodPut, "/planes/azure/azure/providers/Microsoft.Storage/storageAccounts/sa"},
		{"escaped", http.MethodGet, cloudAWSScope + "/providers/AWS.S3/Bucket/b%2F1"},
		{"radius", http.MethodGet, authorityTarget},
	} {
		t.Run("outside "+tc.name, func(t *testing.T) {
			_, err := cloudPair(Route{Method: tc.method, Path: tc.path})
			require.Error(t, err)
		})
	}
	// Only the exact cloudPair form is a valid cloud pair.
	for _, check := range []authorization.Check{
		{Permission: "AWS.S3/Bucket/read", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1"},
		{Permission: "aws.s3/bucket/read", Target: cloudAWSScope + "/providers/AWS.S3/Bucket/b1"},
		{Permission: "aws.s3/bucket/write", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket"},
		{Permission: "aws.s3/bucket/list", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1"},
	} {
		require.Error(t, validCloudCheck(check), check)
	}
}

func TestEnvironmentCloudScope(t *testing.T) {
	for _, tc := range []struct {
		name, kind, body string
		want             CloudScope
		err              error
	}{
		{"applications core", "Applications.Core/environments",
			`{"properties":{"providers":{"aws":{"scope":"/planes/aws/aws/accounts/123456789012/regions/us-east-1"},"azure":{"scope":"/subscriptions/Sub/resourceGroups/RG"}}}}`,
			CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-east-1", Azure: "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"}, nil},
		{"radius core", "Radius.Core/environments",
			`{"properties":{"providers":{"aws":{"accountId":"123456789012","region":"US-East-1"},"azure":{"subscriptionId":"Sub","resourceGroupName":"RG"}}}}`,
			CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-east-1", Azure: "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"}, nil},
		{"radius core subscription", "Radius.Core/environments",
			`{"properties":{"providers":{"azure":{"subscriptionId":"sub"}}}}`, CloudScope{Azure: "/planes/azure/azure/subscriptions/sub"}, nil},
		{"none", "Applications.Core/environments", `{"properties":{}}`, CloudScope{}, nil},
		{"malformed scope", "Applications.Core/environments",
			`{"properties":{"providers":{"aws":{"scope":"/planes/aws/aws/accounts/1"},"azure":{"scope":"/planes/azure/x"}}}}`, CloudScope{}, nil},
		{"incomplete aws", "Radius.Core/environments", `{"properties":{"providers":{"aws":{"accountId":"1"}}}}`, CloudScope{}, nil},
		{"segment escape", "Radius.Core/environments",
			`{"properties":{"providers":{"aws":{"accountId":"1/regions/x","region":"r"}}}}`, CloudScope{}, nil},
		{"agreeing variants", "Applications.Core/environments",
			`{"properties":{"providers":{"azure":{"scope":"/subscriptions/s/resourceGroups/g","Scope":"/subscriptions/S/resourcegroups/G"}}}}`,
			CloudScope{Azure: "/planes/azure/azure/subscriptions/s/resourcegroups/g"}, nil},
		{"conflicting variants", "Applications.Core/environments",
			`{"properties":{"Providers":{"azure":{"scope":"/subscriptions/s/resourceGroups/g"}},"providers":{"azure":{"scope":"/subscriptions/s/resourceGroups/other"}}}}`,
			CloudScope{}, ErrCloudScopeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EnvironmentCloudScope(tc.kind, []byte(tc.body))
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, got)
		})
	}
	_, err := EnvironmentCloudScope("Applications.Core/containers", []byte(`{}`))
	require.Error(t, err)

	scope := CloudScope{AWS: "/planes/aws/aws/accounts/1/regions/r", Azure: "/planes/azure/azure/subscriptions/s/resourcegroups/g"}
	// An environment that declares a cloud admits that cloud's resources
	// anywhere the credential reaches.
	require.True(t, scope.Declares("/planes/aws/aws/accounts/2/regions/r2/providers/aws.s3/bucket/b"))
	require.True(t, scope.Declares("/planes/azure/azure/subscriptions/S2/resourceGroups/G2/providers/x.y/z/n"))
	require.False(t, CloudScope{Azure: scope.Azure}.Declares("/planes/aws/aws/accounts/1/regions/r/providers/aws.s3/bucket/b"))
	require.False(t, CloudScope{AWS: scope.AWS}.Declares("/planes/azure/azure/subscriptions/s/resourcegroups/g/providers/x.y/z/n"))
	require.False(t, scope.Declares("/planes/radius/local/resourcegroups/g/providers/x.y/z/n"))
}

type fakeEnvironments struct {
	scope CloudScope
	err   error
	reads []string
}

func (f *fakeEnvironments) CloudScope(_ context.Context, environment string) (CloudScope, error) {
	f.reads = append(f.reads, environment)
	return f.scope, f.err
}

func TestAuthorityCloudPlan(t *testing.T) {
	awsWrite := cloudAWSScope + "/providers/AWS.S3/Bucket/b1"
	awsLookup := cloudAWSScope + "/providers/AWS.EC2/VPC/:get"
	azureWrite := cloudAzureScope + "/providers/Microsoft.Storage/storageAccounts/sa"
	cloudPlan := func(f *authorityFixture) {
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: awsWrite}, Route{Method: http.MethodPut, Path: azureWrite})
		f.plan.Reads = append(f.plan.Reads, Route{Method: http.MethodPost, Path: awsLookup})
	}
	inScope := CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-east-1", Azure: "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"}

	t.Run("pairs and credential use", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		cloudPlan(f)
		environments := &fakeEnvironments{scope: inScope}
		a.options.Environments = environments
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Equal(t, []string{f.bounds.Environment}, environments.reads)
		awsPair := model.ActionTarget{Action: "aws.s3/bucket/write", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1"}
		lookupPair := model.ActionTarget{Action: "aws.ec2/vpc/read", Target: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.ec2/vpc"}
		azurePair := model.ActionTarget{Action: "microsoft.storage/storageaccounts/write", Target: "/planes/azure/azure/subscriptions/sub/resourcegroups/rg/providers/microsoft.storage/storageaccounts/sa"}
		awsCredential := model.ActionTarget{Action: "System.AWS/credentials/use/action", Target: "/planes/aws/aws"}
		azureCredential := model.ActionTarget{Action: "System.Azure/credentials/use/action", Target: "/planes/azure/azure"}
		for _, pair := range []model.ActionTarget{awsPair, lookupPair, azurePair, awsCredential, azureCredential} {
			require.Contains(t, record.Approval.Bounds, pair)
		}
		require.Contains(t, record.Approval.Routes, awsPair)
		require.Contains(t, record.Approval.Routes, lookupPair)
		require.Contains(t, record.Approval.Routes, azurePair)
		require.NotContains(t, record.Approval.Routes, awsCredential)
		require.NotContains(t, record.Approval.Routes, azureCredential)
		// The user overlay checks credential use, never cloud pairs.
		require.Contains(t, f.policyChecks, authorization.Check{Permission: "System.AWS/credentials/use/action", Target: "/planes/aws/aws"})
		require.Contains(t, f.policyChecks, authorization.Check{Permission: "System.Azure/credentials/use/action", Target: "/planes/azure/azure"})
		require.False(t, slices.ContainsFunc(f.policyChecks, isCloudPair))
	})

	t.Run("user denies credential use", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		cloudPlan(f)
		a.options.Environments = &fakeEnvironments{scope: inScope}
		f.denied = true
		_, err := a.Issue(t.Context(), authorityRequest())
		requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
	})

	t.Run("expansion's environment write", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		cloudPlan(f)
		f.plan.EnvironmentScope = &inScope
		_, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		// The expansion's scope is the only scope: an existing environment
		// cannot widen it.
		narrow := CloudScope{AWS: inScope.AWS}
		f.plan.EnvironmentScope = &narrow
		a.options.Environments = &fakeEnvironments{scope: inScope}
		_, err = a.Issue(t.Context(), authorityRequest())
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	})

	for _, tc := range []struct {
		name         string
		environments EnvironmentScopes
		code         string
	}{
		{"no reader", nil, v1.CodeAuthorizationUnavailable},
		{"reader fails", &fakeEnvironments{err: errors.New("unavailable")}, v1.CodeAuthorizationUnavailable},
		{"no environment", &fakeEnvironments{err: ErrEnvironmentNotFound}, v1.CodeGrantScopeExceeded},
		// The credential, not the environment's scope, limits where a
		// declared cloud's routes go.
		{"other region and group", &fakeEnvironments{scope: CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-west-2", Azure: "/planes/azure/azure/subscriptions/sub/resourcegroups/other"}}, ""},
		{"aws not declared", &fakeEnvironments{scope: CloudScope{Azure: inScope.Azure}}, v1.CodeGrantScopeExceeded},
		{"azure not declared", &fakeEnvironments{scope: CloudScope{AWS: inScope.AWS}}, v1.CodeGrantScopeExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			cloudPlan(f)
			a.options.Environments = tc.environments
			_, err := a.Issue(t.Context(), authorityRequest())
			if tc.code == "" {
				require.NoError(t, err)
				return
			}
			requireAuthorityCode(t, err, tc.code)
		})
	}

	// The engine deploys into the resource group the provider configuration
	// names even when no route targets Azure, so the environment must declare
	// Azure too.
	for _, tc := range []struct {
		name  string
		scope CloudScope
		code  string
	}{
		{"azure group in other subscription", CloudScope{Azure: "/planes/azure/azure/subscriptions/other"}, ""},
		{"azure group without azure scope", CloudScope{AWS: inScope.AWS}, v1.CodeGrantScopeExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			f.plan.AzureScope = "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"
			environments := &fakeEnvironments{scope: tc.scope}
			a.options.Environments = environments
			_, err := a.Issue(t.Context(), authorityRequest())
			require.Equal(t, []string{f.bounds.Environment}, environments.reads)
			if tc.code == "" {
				require.NoError(t, err)
				return
			}
			requireAuthorityCode(t, err, tc.code)
		})
	}

	t.Run("no cloud routes reads no environment", func(t *testing.T) {
		_, a := newAuthorityFixture(t)
		environments := &fakeEnvironments{err: errors.New("unavailable")}
		a.options.Environments = environments
		_, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Empty(t, environments.reads)
	})

	for _, route := range []Route{
		{Method: http.MethodGet, Path: cloudAWSScope + "/providers/AWS.S3/Bucket/b1"},
		{Method: http.MethodPost, Path: awsLookup},
		{Method: http.MethodPut, Path: cloudAWSScope + "/providers/AWS.S3/Bucket"},
	} {
		t.Run("rejects request "+route.Method+" "+route.Path, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			a.options.Environments = &fakeEnvironments{scope: inScope}
			f.plan.Requests = append(f.plan.Requests, route)
			_, err := a.Issue(t.Context(), authorityRequest())
			requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		})
	}
}

// A cloud resource a source record created is deleted from the inventory by
// its ID alone, after its environment is gone: the delete-only record plans
// the delete and bounds the credential use, and the user overlay checks only
// the credential use.
func TestDeriveDeleteOnlyCloudOutput(t *testing.T) {
	const bucket = "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1"
	f, a, _ := newControllerFixture(t)
	f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: bucket})
	a.options.Environments = &fakeEnvironments{scope: CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-east-1"}}
	source := issueSource(t, a)
	w := claimOn(t, f.store, source, etagOf(t, f.store, source.ID), "aws.s3/bucket/write", bucket)
	w.prepare(t, f.store, bucket)
	_, err := f.store.RecordOwnedOutput(t.Context(), w.envelope, worker, w.attempt, bucket, w.preparationID)
	require.NoError(t, err)
	_, err = f.store.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace,
		func(model.Approval) bool { return false })
	require.NoError(t, err)

	// The environment no longer exists.
	a.options.Environments = &fakeEnvironments{err: ErrEnvironmentNotFound}
	f.policyChecks = nil
	records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, records, 1)
	approval := records[0].Approval
	deletePair := model.ActionTarget{Action: "aws.s3/bucket/delete", Target: bucket}
	credential := model.ActionTarget{Action: "System.AWS/credentials/use/action", Target: "/planes/aws/aws"}
	require.Equal(t, []model.ActionTarget{deletePair}, approval.Routes)
	require.ElementsMatch(t, []model.ActionTarget{deletePair, credential}, approval.Bounds)
	require.Equal(t, DeleteOnlyDigest([]string{bucket}), approval.TemplateDigest, "the digest names the deleted resources only")
	require.Equal(t, []authorization.Check{{Permission: credential.Action, Target: credential.Target}}, f.policyChecks)
}

func TestAuthorityAzureLookupGate(t *testing.T) {
	deploymentWrite := authorization.Check{Permission: "Applications.Core/containers/write", Target: strings.ToLower(authorityTarget)}

	t.Run("user denies the deployment", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		environments := &fakeEnvironments{}
		a.options.Environments = environments
		f.azure, f.denied = true, true
		_, err := a.Issue(t.Context(), authorityRequest())
		requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
		require.Zero(t, f.azureLookups)
		require.Empty(t, environments.reads)
		require.Equal(t, []authorization.Check{deploymentWrite}, f.policyChecks)
	})

	// An authorized caller's lookup reads no environment: the credential,
	// not the environment's scope, limits which pairs the engine can use.
	t.Run("user allows the deployment", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		environments := &fakeEnvironments{err: errors.New("unexpected")}
		a.options.Environments = environments
		f.azure = true
		_, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Equal(t, 1, f.azureLookups)
		require.Empty(t, environments.reads)
	})

	// A nested deployment's caller is its parent's engine, which UCP already
	// authorized.
	t.Run("nested", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		parent := issueParent(t, f, a)
		environments := &fakeEnvironments{err: errors.New("unexpected")}
		a.options.Environments = environments
		f.azure = true
		_, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
		require.NoError(t, err)
		require.Equal(t, 1, f.azureLookups)
		require.Empty(t, environments.reads)
	})
}
