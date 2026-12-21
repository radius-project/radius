// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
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
		{"applications core GCP", "Applications.Core/environments",
			`{"properties":{"providers":{"gcp":{"scope":"/planes/gcp/gcp/projects/demo-project/locations/global"}}}}`,
			CloudScope{GCP: "/planes/gcp/gcp/projects/demo-project/locations/global"}, nil},
		{"radius core GCP", "Radius.Core/environments",
			`{"properties":{"providers":{"gcp":{"project":"demo-project","location":"global"}}}}`,
			CloudScope{GCP: "/planes/gcp/gcp/projects/demo-project/locations/global"}, nil},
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
	// scopes, when set, are each environment's scope by ID; others have none.
	scopes map[string]CloudScope
	err    error
	reads  []string

	applicationEnvironment string
	applicationErr         error
	applicationReads       []string

	// appNamespaces are each application's Kubernetes namespace by ID.
	appNamespaces map[string]string

	// namespaces are each environment's Kubernetes namespace by ID.
	namespaces     map[string]string
	namespaceErr   error
	namespaceReads []string

	// recipes are registrations by lowercased "<environment> <type> <name>".
	recipes     map[string]RecipeRegistration
	recipeErr   error
	recipeReads []string
}

func (f *fakeEnvironments) KubernetesNamespace(_ context.Context, environment string) (string, error) {
	f.namespaceReads = append(f.namespaceReads, environment)
	return f.namespaces[environment], f.namespaceErr
}

func (f *fakeEnvironments) ApplicationNamespace(_ context.Context, application string) (string, error) {
	return f.appNamespaces[application], nil
}

func (f *fakeEnvironments) CloudScope(_ context.Context, environment string) (CloudScope, error) {
	f.reads = append(f.reads, environment)
	if f.scopes != nil {
		return f.scopes[environment], f.err
	}
	return f.scope, f.err
}

func (f *fakeEnvironments) ApplicationEnvironment(_ context.Context, application string) (string, error) {
	f.applicationReads = append(f.applicationReads, application)
	return f.applicationEnvironment, f.applicationErr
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
}

// TestAuthorityCloudEnvironment covers a deployment that names several
// environments and plans raw cloud work, which names no environment: its
// credential is the one environment whose providers match the providerConfig.
func TestAuthorityCloudEnvironment(t *testing.T) {
	awsWrite := cloudAWSScope + "/providers/AWS.S3/Bucket/b1"
	awsA := "/planes/aws/aws/accounts/123456789012/regions/us-east-1"
	awsB := "/planes/aws/aws/accounts/210987654321/regions/us-west-2"
	multi := func(f *authorityFixture) (string, string) {
		envA := f.bounds.Environment
		envB := authorityScope + "/providers/Applications.Core/environments/envb"
		f.plan.Bounds.Environment, f.plan.Bounds.Environments = "", []string{envA, envB}
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: awsWrite})
		return envA, envB
	}

	t.Run("providerConfig selects one environment", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		envA, envB := multi(f)
		f.plan.AWSScope = awsA
		a.options.Environments = &fakeEnvironments{scopes: map[string]CloudScope{envA: {AWS: awsA}, envB: {AWS: awsB}}}
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Equal(t, envA, record.Approval.CloudEnvironment)
		require.Empty(t, record.Approval.Environment)
	})

	t.Run("an environment the template writes is selected by its written scope", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		envA, envB := multi(f)
		f.plan.AWSScope = awsB
		f.plan.EnvironmentScopes = map[string]CloudScope{strings.ToLower(envB): {AWS: awsB}}
		environments := &fakeEnvironments{scopes: map[string]CloudScope{envA: {AWS: awsA}}}
		a.options.Environments = environments
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Equal(t, envB, record.Approval.CloudEnvironment)
		require.Equal(t, []string{envA}, environments.reads)
	})

	t.Run("the only environment that declares the cloud", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		envA, envB := multi(f)
		a.options.Environments = &fakeEnvironments{scopes: map[string]CloudScope{envA: {}, envB: {AWS: awsB}}}
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Equal(t, envB, record.Approval.CloudEnvironment)
	})

	for name, tc := range map[string]struct {
		awsScope string
		scopes   func(envA, envB string) map[string]CloudScope
	}{
		"no environment matches the providerConfig": {awsScope: "/planes/aws/aws/accounts/999999999999/regions/eu-west-1",
			scopes: func(envA, envB string) map[string]CloudScope {
				return map[string]CloudScope{envA: {AWS: awsA}, envB: {AWS: awsB}}
			}},
		"no environment declares the cloud": {
			scopes: func(envA, envB string) map[string]CloudScope { return map[string]CloudScope{envA: {}, envB: {}} }},
		"several environments match": {
			scopes: func(envA, envB string) map[string]CloudScope {
				return map[string]CloudScope{envA: {AWS: awsA}, envB: {AWS: awsB}}
			}},
		"several environments match the providerConfig": {awsScope: awsA,
			scopes: func(envA, envB string) map[string]CloudScope {
				return map[string]CloudScope{envA: {AWS: awsA}, envB: {AWS: awsA}}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			envA, envB := multi(f)
			f.plan.AWSScope = tc.awsScope
			a.options.Environments = &fakeEnvironments{scopes: tc.scopes(envA, envB)}
			_, err := a.Issue(t.Context(), authorityRequest())
			requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		})
	}

	t.Run("a single environment needs no cloud environment", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: awsWrite})
		a.options.Environments = &fakeEnvironments{scope: CloudScope{AWS: awsA}}
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Empty(t, record.Approval.CloudEnvironment)
	})

	t.Run("a plan without cloud work selects none", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		envA, envB := multi(f)
		f.plan.Requests = f.plan.Requests[:1]
		environments := &fakeEnvironments{scopes: map[string]CloudScope{envA: {AWS: awsA}, envB: {AWS: awsA}}}
		a.options.Environments = environments
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Empty(t, record.Approval.CloudEnvironment)
		require.Empty(t, environments.reads)
	})
}

func (f *fakeEnvironments) RecipeRegistration(_ context.Context, environment, resourceType, name string) (RecipeRegistration, error) {
	f.recipeReads = append(f.recipeReads, environment+" "+resourceType+" "+name)
	if f.recipeErr != nil {
		return RecipeRegistration{}, f.recipeErr
	}
	recipe, ok := f.recipes[strings.ToLower(environment+" "+resourceType+" "+name)]
	if !ok {
		return RecipeRegistration{}, ErrRecipeNotRegistered
	}
	return recipe, nil
}
