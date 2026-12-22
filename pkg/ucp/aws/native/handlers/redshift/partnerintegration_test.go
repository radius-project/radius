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

package redshift

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const partnerTestRegion = "us-west-2"

// partnerSchema returns the hand-written schema of AWS::Redshift::PartnerIntegration.
func partnerSchema(t *testing.T) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/aws-redshift-partnerintegration.json")
	require.NoError(t, err)
	return string(b)
}

// partnerProps returns the properties of an integration of Fivetran with the database dev of the fake's cluster,
// with changes, where a nil value removes the property.
func partnerProps(changes map[string]any) map[string]any {
	properties := map[string]any{
		"AccountId":         partnerAccount,
		"ClusterIdentifier": partnerCluster,
		"DatabaseName":      "dev",
		"PartnerName":       "Fivetran",
	}
	for k, v := range changes {
		if v == nil {
			delete(properties, k)
		} else {
			properties[k] = v
		}
	}
	return properties
}

const partnerTestID = partnerAccount + "|" + partnerCluster + "|dev|Fivetran"

func newPartnerAPI() *partnerFake {
	store := awsfake.NewCloudControl()
	addPartnerClusters(store)
	return newPartnerFake(store)
}

func Test_Suite_PartnerIntegration(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    partnerType,
		Schema:      partnerSchema(t),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addPartnerClusters(store)
			return NewPartnerIntegration(newPartnerFake(store))
		},
		Properties:       partnerProps(nil),
		Identifier:       partnerTestID,
		Changed:          partnerProps(nil),
		CreateOnlyChange: partnerProps(map[string]any{"PartnerName": "Etleap"}),
		IdentifierProperties: func(identifier string) map[string]any {
			parts := strings.Split(identifier, "|")
			return map[string]any{"AccountId": parts[0], "ClusterIdentifier": parts[1], "DatabaseName": parts[2], "PartnerName": parts[3]}
		},
		Invalid: []map[string]any{
			partnerProps(map[string]any{"AccountId": "12345"}),
			partnerProps(map[string]any{"ClusterIdentifier": "Analytics"}),
			partnerProps(map[string]any{"ClusterIdentifier": "1analytics"}),
			partnerProps(map[string]any{"DatabaseName": "1dev"}),
			partnerProps(map[string]any{"DatabaseName": strings.Repeat("d", 128)}),
			partnerProps(map[string]any{"PartnerName": "Five tran"}),
			partnerProps(map[string]any{"PartnerName": 5}),
		},
		API: partnerAPI,
	})
}

func Test_PartnerIntegration_ReadStatus(t *testing.T) {
	api := newPartnerAPI()
	h := NewPartnerIntegration(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(nil)})
	require.NoError(t, err)
	require.Equal(t, partnerTestID, id)
	properties, err := h.Read(t.Context(), native.RegionScope(partnerTestRegion), id)
	require.NoError(t, err)
	require.Equal(t, partnerProps(nil), properties, "AWS returns no status until the partner reports one")

	// The partner reports a status with UpdatePartnerStatus, which the handler never calls.
	stored := maps.Clone(api.store.Resource(partnerType, id))
	stored["Status"], stored["StatusMessage"] = "RuntimeFailure", "the sync failed"
	api.store.Put(partnerType, id, stored)
	properties, err = h.Read(t.Context(), native.RegionScope(partnerTestRegion), id)
	require.NoError(t, err)
	require.Equal(t, partnerProps(map[string]any{"Status": "RuntimeFailure", "StatusMessage": "the sync failed"}), properties)
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(partnerTestRegion), Identifier: id, Desired: partnerProps(nil)}))
	require.Equal(t, 1, api.calls["AddPartner"], "an update sends nothing")
}

// Test_PartnerIntegration_OtherIntegrations checks that Read finds only the integration the identifier names, when
// the cluster has others of the same database or partner.
func Test_PartnerIntegration_OtherIntegrations(t *testing.T) {
	api := newPartnerAPI()
	h := NewPartnerIntegration(api)
	for _, properties := range []map[string]any{
		partnerProps(map[string]any{"PartnerName": "Etleap"}),
		partnerProps(map[string]any{"DatabaseName": "sales"}),
		partnerProps(map[string]any{"ClusterIdentifier": "reports"}),
	} {
		_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: properties})
		require.NoError(t, err)
	}
	_, err := h.Read(t.Context(), native.RegionScope(partnerTestRegion), partnerTestID)
	require.ErrorIs(t, err, native.ErrNotFound)
	progress, err := h.Progress(t.Context(), native.RegionScope(partnerTestRegion), partnerTestID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a create AWS doesn't list is gone: %v", progress)
}

func Test_PartnerIntegration_Errors(t *testing.T) {
	api := newPartnerAPI()
	h := NewPartnerIntegration(api)

	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(partnerTestRegion), partnerTestID), native.ErrNotFound)
	missingCluster := partnerAccount + "|missing|dev|Fivetran"
	_, err := h.Read(t.Context(), native.RegionScope(partnerTestRegion), missingCluster)
	require.ErrorIs(t, err, native.ErrNotFound, "a cluster AWS doesn't have has no integrations")
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(partnerTestRegion), missingCluster), native.ErrNotFound)

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(map[string]any{"PartnerName": "Sisu"})})
	require.ErrorContains(t, err, partnerNotFound, "AWS's error is returned as it is; the real SDK's is a 404, which awsapi.Rejected reports as rejected")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(map[string]any{"PartnerName": "Five tran"})})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, 1, api.calls["AddPartner"], "an invalid value is never sent")
	id, err := h.Identifier(partnerProps(map[string]any{"DatabaseName": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without every value gives no identifier")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(map[string]any{"DatabaseName": nil})})
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, 1, api.calls["AddPartner"])

	for _, identifier := range []string{"", "a|b", partnerAccount + "|Analytics|dev|Fivetran", partnerTestID + "|extra"} {
		_, err = h.Read(t.Context(), native.RegionScope(partnerTestRegion), identifier)
		require.ErrorAs(t, err, &failure, identifier)
		require.ErrorAs(t, h.Delete(t.Context(), native.RegionScope(partnerTestRegion), identifier), &failure, identifier)
		_, err = h.Progress(t.Context(), native.RegionScope(partnerTestRegion), identifier, native.OperationCreate)
		require.ErrorAs(t, err, &failure, identifier)
	}

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(nil)})
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), native.RegionScope(partnerTestRegion), partnerTestID))
	progress, err := h.Progress(t.Context(), native.RegionScope(partnerTestRegion), partnerTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "listed", Waiting: "deleted"}, progress, "AWS may still list a deleted integration")
	_, err = h.Progress(t.Context(), native.RegionScope(partnerTestRegion), partnerTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	api.errs["DescribePartners"] = partnerFault("Throttling", "slow down")
	_, err = h.Progress(t.Context(), native.RegionScope(partnerTestRegion), partnerTestID, native.OperationCreate)
	require.ErrorContains(t, err, "Throttling")
	_, err = h.List(t.Context(), native.RegionScope(partnerTestRegion))
	require.Error(t, err, "AWS lists integrations only per cluster")
}

// Test_PartnerIntegration_CreateLostResponse checks that an add AWS may have applied, whose response was lost, returns
// the integration's identifier with the unknown outcome, so UCP and a recording's cleanup know what AWS may have.
func Test_PartnerIntegration_CreateLostResponse(t *testing.T) {
	id, err := NewPartnerIntegration(redshift.NewFromConfig(allResponsesLost())).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(nil)})
	require.Error(t, err)
	require.False(t, errors.As(err, new(*native.Failure)), "a lost response is an unknown outcome")
	require.Equal(t, partnerTestID, id)
}

// appliedThenThrottled returns an AWS config whose first call AWS applies but answers with a server error, and whose
// later calls AWS throttles with HTTP 400, as Redshift does. calls counts the calls sent.
func appliedThenThrottled() (aws.Config, *int) {
	calls := 0
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		status, code := http.StatusBadRequest, "Throttling"
		if calls == 1 {
			status, code = http.StatusInternalServerError, "InternalFailure"
		}
		body := `<ErrorResponse><Error><Type>Sender</Type><Code>` + code + `</Code><Message>m</Message></Error><RequestId>1</RequestId></ErrorResponse>`
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return aws.Config{
		Region:      partnerTestRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient:  &http.Client{Transport: transport},
	}, &calls
}

// Test_PartnerIntegration_AppliedThenThrottled checks that an add AWS may have applied is never reported as rejected,
// even when the SDK would retry it and AWS would throttle the retry. A rejected first create removes UCP's record,
// which would leave an integration AWS made unmanaged.
func Test_PartnerIntegration_AppliedThenThrottled(t *testing.T) {
	cfg, calls := appliedThenThrottled()
	id, err := NewPartnerIntegration(redshift.NewFromConfig(cfg)).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(nil)})
	require.Error(t, err)
	var failure *native.Failure
	require.False(t, errors.As(err, &failure), "AWS may have applied the add, so the outcome is unknown, not %v", failure)
	require.Equal(t, partnerTestID, id, "UCP keeps the identifier, so a later deploy or delete finds the integration")
	require.Equal(t, 1, *calls, "the SDK doesn't send an add again")
}

// Test_ChangesSentOnce checks every call that changes AWS: when AWS may have applied it, and a retry would be
// throttled, the call is sent once and its outcome is unknown, never rejected. A rejected first create removes UCP's
// record of what AWS made, and a rejected update or delete reports a failure for a change AWS applied.
func Test_ChangesSentOnce(t *testing.T) {
	profileUpdate := jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/AuthenticationProfileContent", Value: `{"a":"2"}`}}
	for name, call := range map[string]func(ctx context.Context, cfg aws.Config) error{
		"AddPartner": func(ctx context.Context, cfg aws.Config) error {
			_, err := NewPartnerIntegration(redshift.NewFromConfig(cfg)).Create(ctx, native.CreateRequest{Scope: native.RegionScope(partnerTestRegion), Properties: partnerProps(nil)})
			return err
		},
		"DeletePartner": func(ctx context.Context, cfg aws.Config) error {
			return NewPartnerIntegration(redshift.NewFromConfig(cfg)).Delete(ctx, native.RegionScope(partnerTestRegion), partnerTestID)
		},
		"CreateAuthenticationProfile": func(ctx context.Context, cfg aws.Config) error {
			_, err := NewAuthenticationProfile(redshift.NewFromConfig(cfg)).Create(ctx, native.CreateRequest{Scope: native.RegionScope(profileTestRegion), Properties: profileProps("odbc", `{"a":"1"}`)})
			return err
		},
		"ModifyAuthenticationProfile": func(ctx context.Context, cfg aws.Config) error {
			return NewAuthenticationProfile(redshift.NewFromConfig(cfg)).Update(ctx, native.UpdateRequest{
				Scope: native.RegionScope(profileTestRegion), Identifier: "odbc", Desired: profileProps("odbc", `{"a":"2"}`), Patch: profileUpdate,
			})
		},
		"DeleteAuthenticationProfile": func(ctx context.Context, cfg aws.Config) error {
			return NewAuthenticationProfile(redshift.NewFromConfig(cfg)).Delete(ctx, native.RegionScope(profileTestRegion), "odbc")
		},
		"RegisterNamespace": func(ctx context.Context, cfg aws.Config) error {
			_, err := NewNamespaceRegistration(redshift.NewFromConfig(cfg), nil).Create(ctx, native.CreateRequest{Scope: native.RegionScope(registrationTestRegion), Properties: provisionedRegistration("warehouse", registrationConsumer)})
			return err
		},
		"DeregisterNamespace": func(ctx context.Context, cfg aws.Config) error {
			return NewNamespaceRegistration(redshift.NewFromConfig(cfg), nil).Delete(ctx, native.RegionScope(registrationTestRegion), "warehouse|"+registrationConsumer)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, calls := appliedThenThrottled()
			err := call(t.Context(), cfg)
			require.Error(t, err)
			var failure *native.Failure
			require.False(t, errors.As(err, &failure), "AWS may have applied the call, so the outcome is unknown, not %v", failure)
			require.False(t, errors.Is(err, native.ErrNotFound))
			require.Equal(t, 1, *calls, "the SDK doesn't send the call again")
		})
	}
}
