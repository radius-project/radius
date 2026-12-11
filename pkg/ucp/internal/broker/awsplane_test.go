// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"cmp"
	"errors"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
)

type awsPlaneEdit func(*testing.T, *brokerFixture, *credentialbroker.AWSPlaneWork)

// awsPlaneToken issues for the fixture's AWS target after edit. UCP calls the
// broker in-process with the AWS-plane request's context, so no component
// identity is bound. The caller-is-UCP check is structural.
func awsPlaneToken(t *testing.T, config fixtureConfig, edit awsPlaneEdit) (*brokerFixture, *credentialbroker.AWSToken, error) {
	t.Helper()
	config.target = cmp.Or(config.target, awsTarget)
	f := newFixture(t, config)
	work := credentialbroker.AWSPlaneWork{RecordID: f.grant.Envelope.RecordID, ResourceID: awsTarget, Action: "AWS.S3/Bucket/write"}
	if edit != nil {
		edit(t, f, &work)
	}
	token, err := f.broker.AWSPlaneToken(t.Context(), work)
	return f, token, err
}

func TestAWSPlaneToken(t *testing.T) {
	for name, tc := range map[string]struct {
		config   fixtureConfig
		edit     awsPlaneEdit
		duration time.Duration
	}{
		"capped at record expiry": {config: fixtureConfig{expiresIn: 30 * time.Minute}, duration: 30 * time.Minute},
		// The AWS-plane hop checks the record, not an operation lease: UCP is
		// not the operation's holder.
		"ignores the operation lease": {edit: func(_ *testing.T, f *brokerFixture, _ *credentialbroker.AWSPlaneWork) {
			f.now = f.now.Add(10 * time.Minute)
		}},
		// A target may be in any account or region the registered credential
		// can reach. The issued principal must still be in the environment
		// account, and the token is issued for the target's region.
		"environment in another region": {config: fixtureConfig{environment: awsEnv("/planes/aws/aws/accounts/123456789012/regions/us-east-1")}},
		"environment in another account": {
			config: fixtureConfig{environment: awsEnv("/planes/aws/aws/accounts/210987654321/regions/us-west-2")},
			edit: func(_ *testing.T, f *brokerFixture, _ *credentialbroker.AWSPlaneWork) {
				f.aws.token.AccountID = "210987654321"
			},
		},
		"delete-only work with an inventory": {
			config: fixtureConfig{deleteOnly: true},
			edit: func(t *testing.T, f *brokerFixture, w *credentialbroker.AWSPlaneWork) {
				w.Action = "AWS.S3/Bucket/delete"
				f.rebuild(t, func(o *Options) { o.Inventory = f.store.InventoryReader })
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, token, err := awsPlaneToken(t, tc.config, tc.edit)
			require.NoError(t, err)
			require.Equal(t, f.wantAWSToken("us-west-2"), token)
			require.Equal(t, []AWSIssueRequest{{
				Region: "us-west-2", Duration: cmp.Or(tc.duration, time.Hour), SessionName: sessionName(f.grant.Envelope.RecordID),
			}}, f.aws.requests)
		})
	}
}

func TestAWSPlaneTokenDenials(t *testing.T) {
	work := func(edit func(*credentialbroker.AWSPlaneWork)) awsPlaneEdit {
		return func(_ *testing.T, _ *brokerFixture, w *credentialbroker.AWSPlaneWork) { edit(w) }
	}
	tests := map[string]struct {
		config        fixtureConfig
		edit          awsPlaneEdit
		code          string
		reachesIssuer bool
	}{
		"no record":   {edit: work(func(w *credentialbroker.AWSPlaneWork) { w.RecordID = "" }), code: v1.CodeCredentialIssuanceDenied},
		"no resource": {edit: work(func(w *credentialbroker.AWSPlaneWork) { w.ResourceID = "" }), code: v1.CodeCredentialIssuanceDenied},
		"no action":   {edit: work(func(w *credentialbroker.AWSPlaneWork) { w.Action = "" }), code: v1.CodeCredentialIssuanceDenied},
		"revoked record": {
			edit: func(t *testing.T, f *brokerFixture, _ *credentialbroker.AWSPlaneWork) { f.revoke(t) },
			code: v1.CodeExecutionRecordNotActive,
		},
		"expired record": {
			edit: func(_ *testing.T, f *brokerFixture, _ *credentialbroker.AWSPlaneWork) {
				f.now = f.now.Add(3 * time.Hour)
			},
			code: v1.CodeExecutionRecordNotActive,
		},
		"unknown record": {
			edit: work(func(w *credentialbroker.AWSPlaneWork) { w.RecordID = "33333333-3333-4333-8333-333333333333" }),
			code: v1.CodeExecutionRecordNotActive,
		},
		"malformed record ID": {edit: work(func(w *credentialbroker.AWSPlaneWork) { w.RecordID = "not-a-uuid" }), code: v1.CodeCredentialIssuanceDenied},
		"resource outside record targets": {
			edit: work(func(w *credentialbroker.AWSPlaneWork) {
				w.ResourceID = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/other"
			}),
			code: v1.CodeGrantScopeExceeded,
		},
		"action outside record bounds": {
			edit: work(func(w *credentialbroker.AWSPlaneWork) { w.Action = "AWS.S3/Bucket/delete" }),
			code: v1.CodeGrantScopeExceeded,
		},
		"non-AWS resource": {
			config: fixtureConfig{target: radiusTarget},
			edit: work(func(w *credentialbroker.AWSPlaneWork) {
				w.ResourceID, w.Action = radiusTarget, "Applications.Datastores/redisCaches/write"
			}),
			code: v1.CodeCredentialIssuanceDenied,
		},
		"delete-only work without an inventory": {
			config: fixtureConfig{deleteOnly: true},
			edit:   work(func(w *credentialbroker.AWSPlaneWork) { w.Action = "AWS.S3/Bucket/delete" }),
			code:   v1.CodeAuthorizationUnavailable,
		},
		"environment without AWS provider": {
			config: fixtureConfig{environment: providersEnv(map[string]any{"azure": map[string]any{"scope": azureEnvScope}})},
			code:   v1.CodeCredentialIssuanceDenied,
		},
		"environment unreadable": {
			config: fixtureConfig{options: func(o *Options) { o.Database = failingDatabase{Client: o.Database, err: errors.New("database down")} }},
			code:   v1.CodeAuthorizationUnavailable,
		},
		"AWS issuance not configured": {
			config: fixtureConfig{options: func(o *Options) { o.AWS = nil }},
			code:   v1.CodeAuthorizationUnavailable,
		},
		"registered credential outside the environment account": {
			config:        fixtureConfig{environment: awsEnv("/planes/aws/aws/accounts/210987654321/regions/us-west-2")},
			code:          v1.CodeCredentialIssuanceDenied,
			reachesIssuer: true,
		},
		"registered credential in another account": {
			edit: func(_ *testing.T, f *brokerFixture, _ *credentialbroker.AWSPlaneWork) {
				f.aws.token.AccountID = "210987654321"
			},
			code:          v1.CodeCredentialIssuanceDenied,
			reachesIssuer: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f, token, err := awsPlaneToken(t, tt.config, tt.edit)
			require.Nil(t, token)
			denialCode(t, err, tt.code)
			require.Equal(t, tt.reachesIssuer, len(f.aws.requests) == 1)
		})
	}
}
