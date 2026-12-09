// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"errors"
	"net/http"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/stretchr/testify/require"
)

func TestAuthorityCloudPlanExtended(t *testing.T) {
	awsWrite := cloudAWSScope + "/providers/AWS.S3/Bucket/b1"
	awsLookup := cloudAWSScope + "/providers/AWS.EC2/VPC/:get"
	azureWrite := cloudAzureScope + "/providers/Microsoft.Storage/storageAccounts/sa"
	cloudPlan := func(f *authorityFixture) {
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: awsWrite}, Route{Method: http.MethodPut, Path: azureWrite})
		f.plan.Reads = append(f.plan.Reads, Route{Method: http.MethodPost, Path: awsLookup})
	}
	inScope := CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-east-1", Azure: "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"}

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
