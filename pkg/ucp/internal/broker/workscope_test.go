// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
)

const (
	secondEnvironmentID = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/environments/other"
	secondApplicationID = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/applications/other"
	strayEnvironmentID  = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/environments/stray"
	rawAWSTarget        = "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/AWS.S3/Bucket/b1"
)

// useDeployment replaces f's grant with one for a deployment record that names
// applications and environments, and routes method on target with body.
func (f *brokerFixture) useDeployment(t *testing.T, applications, environments []string, target, method, body string, cloudEnvironment ...string) {
	t.Helper()
	action := "Applications.Datastores/redisCaches/write"
	if method == http.MethodDelete {
		action = "Applications.Datastores/redisCaches/delete"
	}
	bound := []model.ActionTarget{{Action: action, Target: strings.ToLower(target)}}
	approval := model.Approval{
		Subject: "fixture-user", Submitter: "bicep-de.radius-system.svc", TemplateDigest: "sha256:fixture",
		Applications: applications, Environments: environments,
		Actions: []string{action}, Targets: []string{strings.ToLower(target)}, Bounds: bound, Routes: bound,
	}
	if len(applications) == 1 {
		approval.Application = applications[0]
	}
	if len(environments) == 1 {
		approval.Environment = environments[0]
	}
	if len(cloudEnvironment) > 0 {
		approval.CloudEnvironment = cloudEnvironment[0]
	}
	record, etag, err := f.store.CreateRecord(t.Context(), approval, f.now.Add(time.Hour))
	require.NoError(t, err)
	work := model.RoutedWork{ResourceID: target, Action: action, Input: model.Input{
		Method: method, Path: target, APIVersion: "2023-10-01-preview", Body: []byte(body),
	}}
	envelope, attempt := f.claim(t, recordAndETag{record, etag}, work)
	f.grant = credentialbroker.NewGrant(envelope, attempt, work)
}

// TestDeploymentWorkScope checks that a deployment naming several applications
// or environments scopes each token to the grant's own work item, from data
// UCP bound or stored, and denies a work item it cannot attribute.
func TestDeploymentWorkScope(t *testing.T) {
	refs := func(environment, application string) string {
		raw, err := json.Marshal(references(environment, application))
		require.NoError(t, err)
		return string(raw)
	}
	twoEnvironments := []string{environmentID, secondEnvironmentID}
	twoApplications := []string{applicationID, secondApplicationID}
	for name, tc := range map[string]struct {
		applications, environments []string
		target, method, body       string
		stored                     map[string]map[string]any
		cloudEnvironment           string
		environment, application   string
		code                       string
	}{
		"raw cloud work uses the environment its providerConfig selected": {
			environments: twoEnvironments, target: rawAWSTarget, body: `{"properties":{}}`,
			cloudEnvironment: secondEnvironmentID, environment: secondEnvironmentID,
		},
		// A cloud body's own properties may share Radius reference names
		// with another shape; they are never decoded as references.
		"raw cloud work with a cloud body naming Environment": {
			environments: twoEnvironments, target: rawAWSTarget, body: `{"properties":{"Environment":{"Variables":{"MODE":"prod"}}}}`,
			cloudEnvironment: secondEnvironmentID, environment: secondEnvironmentID,
		},
		"raw cloud work without a selected environment is denied": {
			environments: twoEnvironments, target: rawAWSTarget, body: `{"properties":{}}`, code: v1.CodeCredentialIssuanceDenied,
		},
		"a Radius work item naming no environment ignores the cloud environment": {
			environments: twoEnvironments, body: `{"properties":{}}`, cloudEnvironment: secondEnvironmentID,
			code: v1.CodeCredentialIssuanceDenied,
		},
		"a body naming one of two environments": {
			environments: twoEnvironments, body: refs(secondEnvironmentID, ""), environment: secondEnvironmentID,
		},
		"a body naming one of two applications resolves its environment": {
			applications: twoApplications, environments: twoEnvironments, body: refs("", secondApplicationID),
			stored:      map[string]map[string]any{secondApplicationID: references(secondEnvironmentID, "")},
			environment: secondEnvironmentID, application: secondApplicationID,
		},
		"two applications in one environment": {
			applications: twoApplications, environments: []string{environmentID}, body: refs(environmentID, secondApplicationID),
			environment: environmentID, application: secondApplicationID,
		},
		"an environment target is its own environment": {
			environments: twoEnvironments, target: secondEnvironmentID, body: `{"properties":{}}`, environment: secondEnvironmentID,
		},
		"an application target with its environment": {
			applications: twoApplications, environments: twoEnvironments, target: secondApplicationID,
			body: refs(secondEnvironmentID, ""), environment: secondEnvironmentID, application: secondApplicationID,
		},
		"a delete uses the stored target": {
			environments: twoEnvironments, method: http.MethodDelete,
			stored:      map[string]map[string]any{radiusTarget: references(secondEnvironmentID, "")},
			environment: secondEnvironmentID,
		},
		"an app-less shared resource in the only environment": {
			applications: twoApplications, environments: []string{environmentID}, body: `{"properties":{}}`,
			environment: environmentID,
		},
		"a work item naming no environment of two is denied": {
			environments: twoEnvironments, body: `{"properties":{}}`, code: v1.CodeCredentialIssuanceDenied,
		},
		"an environment outside the approved set is denied": {
			environments: twoEnvironments, body: refs(strayEnvironmentID, ""), code: v1.CodeCredentialIssuanceDenied,
		},
		"an application outside the approved set is denied": {
			applications: twoApplications, environments: twoEnvironments, body: refs(environmentID, "/planes/radius/local/resourceGroups/team/providers/Applications.Core/applications/stray"),
			code: v1.CodeCredentialIssuanceDenied,
		},
		"an application of another environment is denied": {
			applications: twoApplications, environments: twoEnvironments, body: refs(environmentID, secondApplicationID),
			stored: map[string]map[string]any{secondApplicationID: references(secondEnvironmentID, "")},
			code:   v1.CodeCredentialIssuanceDenied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, fixtureConfig{})
			for id, data := range tc.stored {
				require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: id}, Data: data}))
			}
			target := radiusTarget
			if tc.target != "" {
				target = tc.target
			}
			method := http.MethodPut
			if tc.method != "" {
				method = tc.method
			}
			f.useDeployment(t, tc.applications, tc.environments, target, method, tc.body, tc.cloudEnvironment)
			work, read, err := f.broker.admit(f.ctx, f.grant)
			require.NoError(t, err)
			approval, err := f.broker.scopedApproval(f.ctx, read, work)
			if tc.code != "" {
				require.Error(t, err)
				require.Equal(t, tc.code, scopeCode(err))
				denialCode(t, denyScope(work, err), tc.code)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.environment, approval.Environment)
			require.Equal(t, tc.application, approval.Application)
		})
	}
}

// TestDeploymentWorkScopeIssuesForTheWorkItemsEnvironment checks that a
// token for one environment's work uses that environment's cloud scope, not
// another environment of the same deployment.
func TestDeploymentWorkScopeIssuesForTheWorkItemsEnvironment(t *testing.T) {
	f := newFixture(t, fixtureConfig{})
	require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: secondEnvironmentID},
		Data: awsEnv("/planes/aws/aws/accounts/210987654321/regions/us-east-1")}))
	body, err := json.Marshal(references(secondEnvironmentID, ""))
	require.NoError(t, err)
	f.useDeployment(t, nil, []string{environmentID, secondEnvironmentID}, radiusTarget, http.MethodPut, string(body))
	token, err := f.broker.AWSToken(f.ctx, f.grant)
	require.Nil(t, token)
	denialCode(t, err, v1.CodeCredentialIssuanceDenied)
	require.ErrorContains(t, err, "not in the environment account")
	require.Equal(t, "us-east-1", f.aws.requests[0].Region)

	f.useDeployment(t, nil, []string{environmentID, secondEnvironmentID}, radiusTarget, http.MethodPut, `{"properties":{"environment":"`+environmentID+`"}}`)
	token, err = f.broker.AWSToken(f.ctx, f.grant)
	require.NoError(t, err)
	require.Equal(t, f.wantAWSToken("us-west-2"), token)
}

// TestAWSPlaneTokenForMultiEnvironmentRecord checks that UCP's own AWS-plane
// hop issues for the environment UCP selected for a deployment's cloud work,
// as a held operation's token does, and is denied when none was selected.
func TestAWSPlaneTokenForMultiEnvironmentRecord(t *testing.T) {
	for name, selected := range map[string]string{"selected environment": secondEnvironmentID, "no selected environment": ""} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, fixtureConfig{})
			require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: secondEnvironmentID},
				Data: awsEnv("/planes/aws/aws/accounts/210987654321/regions/us-east-1")}))
			f.aws.token.AccountID = "210987654321"
			f.useDeployment(t, nil, []string{environmentID, secondEnvironmentID}, rawAWSTarget, http.MethodPut, `{"properties":{}}`, selected)
			token, err := f.broker.AWSPlaneToken(t.Context(), credentialbroker.AWSPlaneWork{
				RecordID: f.grant.Envelope.RecordID, ResourceID: rawAWSTarget, Action: "Applications.Datastores/redisCaches/write",
			})
			if selected == "" {
				require.Nil(t, token)
				denialCode(t, err, v1.CodeCredentialIssuanceDenied)
				return
			}
			require.NoError(t, err)
			require.Equal(t, f.wantAWSToken("us-east-1"), token)
		})
	}
}
