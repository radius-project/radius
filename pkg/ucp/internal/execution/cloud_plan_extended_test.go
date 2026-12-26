// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"errors"
	"net/http"
	"strings"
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

	// The CLI sends the workspace environment's Azure scope with every
	// deployment, including one into an environment without Azure. With no
	// Azure route the engine only reads that scope's subscription and resource
	// group, as preflight does, so the environment need not declare Azure.
	for _, tc := range []struct {
		name  string
		scope CloudScope
	}{
		{"azure group in other subscription", CloudScope{Azure: "/planes/azure/azure/subscriptions/other"}},
		{"azure group without azure scope", CloudScope{AWS: inScope.AWS}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			f.plan.AzureScope = "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"
			environments := &fakeEnvironments{scope: tc.scope}
			a.options.Environments = environments
			_, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			require.Empty(t, environments.reads)
		})
	}

	t.Run("azure provider config with an expansion environment without azure", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		f.plan.AzureScope = "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"
		f.plan.EnvironmentScope = &CloudScope{}
		f.plan.EnvironmentScopes = map[string]CloudScope{strings.ToLower(f.bounds.Environment): {}}
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Empty(t, record.Approval.PlannedAzureEnvironments)
	})

	t.Run("azure route with azure provider config into environment without azure", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		f.plan.AzureScope = "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: azureWrite})
		a.options.Environments = &fakeEnvironments{scope: CloudScope{AWS: inScope.AWS}}
		_, err := a.Issue(t.Context(), authorityRequest())
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	})

	// The CLI sends the workspace environment's Azure scope with every
	// deployment. A template that names no environment and plans no cloud
	// route is issued: no cloud credential is used for it.
	t.Run("azure provider config without an environment or cloud route", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		f.plan.Bounds.Environment = ""
		f.plan.AzureScope = "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"
		environments := &fakeEnvironments{err: errors.New("unavailable")}
		a.options.Environments = environments
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Empty(t, environments.reads)
		require.Empty(t, record.Approval.PlannedAzureEnvironments)
	})

	t.Run("azure route without an environment", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		f.plan.Bounds.Environment = ""
		f.plan.AzureScope = "/planes/azure/azure/subscriptions/sub/resourcegroups/rg"
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: azureWrite})
		_, err := a.Issue(t.Context(), authorityRequest())
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	})

	// The broker issues the Azure credential for an environment the
	// deployment itself writes before that write is saved only when the
	// record says the approved write declares Azure.
	for _, tc := range []struct {
		name     string
		written  *CloudScope
		existing CloudScope
		want     bool
	}{
		{name: "written environment declares azure", written: &CloudScope{Azure: inScope.Azure}, want: true},
		{name: "written environment declares only aws", written: &CloudScope{AWS: inScope.AWS}},
		{name: "existing environment", existing: CloudScope{Azure: inScope.Azure}},
	} {
		t.Run("planned azure environments: "+tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			f.plan.EnvironmentScope = tc.written
			if tc.written != nil {
				f.plan.EnvironmentScopes = map[string]CloudScope{strings.ToLower(f.bounds.Environment): *tc.written}
			}
			a.options.Environments = &fakeEnvironments{scope: tc.existing}
			record, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			if tc.want {
				require.Equal(t, []string{f.bounds.Environment}, record.Approval.PlannedAzureEnvironments)
			} else {
				require.Empty(t, record.Approval.PlannedAzureEnvironments)
			}
		})
	}

	t.Run("planned azure environments of several environments", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		envA := f.bounds.Environment
		envB := authorityScope + "/providers/Applications.Core/environments/envb"
		envC := authorityScope + "/providers/Applications.Core/environments/envc"
		f.plan.Bounds.Environment, f.plan.Bounds.Environments = "", []string{envC, envA, envB}
		f.plan.EnvironmentScopes = map[string]CloudScope{
			strings.ToLower(envB): {Azure: inScope.Azure}, strings.ToLower(envC): {Azure: inScope.Azure}, strings.ToLower(envA): {AWS: inScope.AWS},
		}
		record, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Equal(t, []string{envB, envC}, record.Approval.PlannedAzureEnvironments)
	})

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
