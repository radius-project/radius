/*
Copyright 2023 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package rds

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_Replay_ActivityStream starts the activity stream of an Aurora PostgreSQL cluster and stops it, against AWS's
// responses. Every property is create-only, so there is no update step. To record it, create the cluster with a
// supported instance class and a customer managed KMS key, and export their ARN and key ID.
func Test_Replay_ActivityStream(t *testing.T) {
	s := awsreplay.New(t, "testdata/activitystream.json")
	properties := map[string]any{
		"ResourceArn": s.Input("RADIUS_REC_AURORA_CLUSTER_ARN"),
		"Mode":        "async",
		"KmsKeyId":    s.Input("RADIUS_REC_KMS_KEY_ID"),
	}
	nativetest.Lifecycle{
		Handler:    NewActivityStream(rds.NewFromConfig(s.Config(t.Context()))),
		Session:    s,
		Properties: properties,
		Poll:       time.Minute,
	}.Run(t)
}

// Test_Replay_TenantDatabase creates a tenant database in an RDS for Oracle CDB instance in the multi-tenant
// configuration, changes its password and tags, and deletes it, against AWS's responses. Deleting it takes a final
// snapshot named with the time of the delete, which Radius never deletes, so delete it by hand after recording. To
// record it, create the instance and export its identifier.
func Test_Replay_TenantDatabase(t *testing.T) {
	s := awsreplay.New(t, "testdata/tenantdatabase.json")
	run := s.Input("RADIUS_REC_RUN")
	password, newPassword := "Rec-"+run+"-Pw1", "Rec-"+run+"-Pw2"
	s.Scrub(password, newPassword)

	h := NewTenantDatabase(rds.NewFromConfig(s.Config(t.Context())))
	if !s.Recording() {
		// The time the cassette was written. A recording keeps the real clock, so each run's final snapshot gets
		// its own name.
		h.now = func() time.Time { return time.Date(2026, 12, 18, 1, 40, 28, 0, time.UTC) }
	}
	properties := map[string]any{
		"DBInstanceIdentifier": s.Input("RADIUS_REC_ORACLE_CDB_INSTANCE"),
		"TenantDBName":         "pdbrec",
		"MasterUsername":       "admin",
		"MasterUserPassword":   password,
		"Tags":                 tags("radius-recording", run),
	}
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: properties,
		// Oracle reports the tenant database's name in uppercase, which the handler's Equivalent matches.
		Want:        with(properties, map[string]any{"TenantDBName": "PDBREC", "MasterUserPassword": nil, "ManageMasterUserPassword": false, "CharacterSetName": "AL32UTF8"}),
		Update:      with(properties, map[string]any{"MasterUserPassword": newPassword, "Tags": tags("radius-recording", run, "team", "a")}),
		WantUpdated: with(properties, map[string]any{"TenantDBName": "PDBREC", "MasterUserPassword": nil, "Tags": tags("radius-recording", run, "team", "a")}),
		Poll:        time.Minute,
	}.Run(t)
}

// Test_Replay_Errors checks how the handlers report RDS's errors, which the SDK reads without a fault when RDS's model
// doesn't list them, such as InvalidParameterValue: a 4xx is a call RDS rejected and applied none of, and a 5xx
// leaves the outcome unknown.
func Test_Replay_Errors(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from RDS's error responses; recording it needs invalid requests to AWS")
	}
	s := awsreplay.New(t, "testdata/errors.json")
	api := rds.NewFromConfig(s.Config(t.Context()))
	tenants, streams := NewTenantDatabase(api), NewActivityStream(api)
	properties := map[string]any{
		"DBInstanceIdentifier": s.Input("RADIUS_REC_ORACLE_CDB_INSTANCE"),
		"TenantDBName":         "pdbrec",
		"MasterUsername":       "admin",
		"MasterUserPassword":   "Abc@12345678",
	}

	_, err := tenants.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: properties})
	requireRejected(t, err, "InvalidParameterValue")

	_, err = tenants.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: properties})
	var failure *native.Failure
	require.Error(t, err)
	require.False(t, errors.As(err, &failure), "a server error leaves the outcome unknown")

	_, err = streams.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: map[string]any{
		"ResourceArn": s.Input("RADIUS_REC_AURORA_CLUSTER_ARN"), "Mode": "async", "KmsKeyId": keyID,
	}})
	requireRejected(t, err, "KMSKeyNotAccessibleFault")
}

// requireRejected requires err to be a client failure RDS applied none of, naming code.
func requireRejected(t *testing.T, err error, code string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, code)
}

// Test_Replay_BusyTenantDatabase creates, changes, and deletes tenant databases while RDS is creating another tenant
// database of the same instance, against AWS's responses. RDS changes one tenant database of an instance at a time,
// so each call waits (native.NotReady), and RDS answers a call sent anyway with InvalidDBInstanceState. Once the
// instance is free, the delete goes through. To record it, create the instance, export its identifier and
// RADIUS_REC_RUN, and set RADIUS_REC_SETUP_PROFILE to an AWS profile that can create a tenant database, so the
// recording itself can run with only the type's declared permissions. The create that makes the instance busy isn't
// recorded. Deleting the tenant database takes a final snapshot, which Radius never deletes, so delete it by hand
// after recording.
func Test_Replay_BusyTenantDatabase(t *testing.T) {
	s := awsreplay.New(t, "testdata/busytenantdatabase.json")
	api := rds.NewFromConfig(s.Config(t.Context()))
	h := NewTenantDatabase(api)
	instance, run := s.Input("RADIUS_REC_ORACLE_CDB_INSTANCE"), s.Input("RADIUS_REC_RUN")
	busy := tenantIdentifier(instance, "pdbbusy")
	password := "Rec-" + run + "-Pw1"
	s.Scrub(password)

	if s.Recording() {
		cfg, err := config.LoadDefaultConfig(t.Context(), config.WithRegion(awsreplay.Region), config.WithSharedConfigProfile(os.Getenv("RADIUS_REC_SETUP_PROFILE")))
		require.NoError(t, err)
		setup := rds.NewFromConfig(cfg)
		t.Cleanup(func() {
			if t.Failed() {
				deleteTenantOnFailure(t, setup, instance, "pdbbusy")
			}
		})
		_, err = setup.CreateTenantDatabase(t.Context(), &rds.CreateTenantDatabaseInput{
			DBInstanceIdentifier: aws.String(instance),
			TenantDBName:         aws.String("pdbbusy"),
			MasterUsername:       aws.String("admin"),
			MasterUserPassword:   aws.String(password),
		})
		require.NoError(t, err)
	}

	second := map[string]any{"DBInstanceIdentifier": instance, "TenantDBName": "pdbtwo", "MasterUsername": "admin", "ManageMasterUserPassword": true}
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: second})
	requireNotReady(t, err, fmt.Sprintf("%q", instance))
	require.Empty(t, id, "RDS made nothing")

	_, err = api.CreateTenantDatabase(t.Context(), &rds.CreateTenantDatabaseInput{
		DBInstanceIdentifier:     aws.String(instance),
		TenantDBName:             aws.String("pdbtwo"),
		MasterUsername:           aws.String("admin"),
		ManageMasterUserPassword: aws.Bool(true),
	}, retryThrottlesOnly)
	require.ErrorContains(t, err, "InvalidDBInstanceState", "RDS rejects a create sent while it changes another tenant database")

	err = h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(awsreplay.Region), Identifier: busy,
		Current: map[string]any{"DBInstanceIdentifier": instance, "TenantDBName": "pdbbusy", "MasterUsername": "admin"},
		Desired: map[string]any{"DBInstanceIdentifier": instance, "TenantDBName": "pdbbusy", "MasterUsername": "admin", "ManageMasterUserPassword": true},
		Patch:   jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/ManageMasterUserPassword", Value: true}},
	})
	requireNotReady(t, err, fmt.Sprintf("%q", instance))
	require.False(t, notReadyOf(err).WriteOnly, "the call sends no write-only value, so UCP waits")

	token := instance + "-pdbbusy-final-" + run
	requireNotReady(t, h.DeleteWithToken(t.Context(), native.RegionScope(awsreplay.Region), busy, token), fmt.Sprintf("%q", instance))

	waitBusyTenant(t, s, h, busy, native.OperationCreate)
	require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(awsreplay.Region), busy, token), "the instance is free")
	waitBusyTenant(t, s, h, busy, native.OperationDelete)
}

// deleteTenantOnFailure deletes the tenant database name of instance, without a final snapshot, after a recording
// failed before the test deleted it. RDS changes one tenant database of an instance at a time, so it tries again while
// the instance is busy.
func deleteTenantOnFailure(t *testing.T, api *rds.Client, instance string, name string) {
	ctx, cancel := awsreplay.CleanupContext(t)
	defer cancel()
	for {
		_, err := api.DeleteTenantDatabase(ctx, &rds.DeleteTenantDatabaseInput{
			DBInstanceIdentifier: aws.String(instance), TenantDBName: aws.String(name), SkipFinalSnapshot: aws.Bool(true),
		})
		switch {
		case err == nil, awsapi.HasCode(err, "TenantDatabaseNotFound"):
			return
		case awsapi.HasCode(err, "InvalidDBInstanceState") && ctx.Err() == nil:
			time.Sleep(15 * time.Second)
		default:
			t.Errorf("failed to delete the tenant database %s of %s after the recording failed, so delete it in AWS: %v", name, instance, err)
			return
		}
	}
}

// waitBusyTenant reads the tenant database's progress until op is done, or for a delete until it is gone.
func waitBusyTenant(t *testing.T, s *awsreplay.Session, h *TenantDatabase, identifier string, op native.Operation) {
	t.Helper()
	for range 90 {
		p, err := h.Progress(t.Context(), native.RegionScope(awsreplay.Region), identifier, op)
		if op == native.OperationDelete && errors.Is(err, native.ErrNotFound) {
			return
		}
		require.NoError(t, err)
		if p.Done {
			require.Nil(t, p.Failure)
			return
		}
		s.Wait(30 * time.Second)
	}
	t.Fatalf("the %s of %s never finished", op, identifier)
}
