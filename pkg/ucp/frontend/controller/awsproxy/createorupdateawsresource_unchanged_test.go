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

package awsproxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// Test_UpdateAWSResource_ValuesAWSReportsDifferently covers redeploys of templates whose values AWS reports in a
// different form: reordered unordered arrays, values AWS normalizes, and empty objects. Neither controller may call
// UpdateResource; the mock fails the test if it is called.
func Test_UpdateAWSResource_ValuesAWSReportsDifferently(t *testing.T) {
	const logGroupSchema = `{
		"typeName": "AWS::Logs::LogGroup",
		"properties": {
			"LogGroupName": {"type": "string"},
			"RetentionInDays": {"type": "integer"},
			"DataProtectionPolicy": {"type": "object"},
			"Arn": {"type": "string"},
			"Tags": {"type": "array", "insertionOrder": false, "uniqueItems": true, "items": {"$ref": "#/definitions/Tag"}}
		},
		"definitions": {"Tag": {"type": "object", "properties": {"Key": {"type": "string"}, "Value": {"type": "string"}}}},
		"readOnlyProperties": ["/properties/Arn"],
		"createOnlyProperties": ["/properties/LogGroupName"],
		"primaryIdentifier": ["/properties/LogGroupName"]
	}`
	const dbSubnetGroupSchema = `{
		"typeName": "AWS::RDS::DBSubnetGroup",
		"properties": {
			"DBSubnetGroupName": {"type": "string"},
			"DBSubnetGroupDescription": {"type": "string"},
			"SubnetIds": {"type": "array", "uniqueItems": false, "insertionOrder": false, "items": {"type": "string"}}
		},
		"createOnlyProperties": ["/properties/DBSubnetGroupName"],
		"propertyTransform": {"/properties/DBSubnetGroupName": "$lowercase(DBSubnetGroupName)"},
		"primaryIdentifier": ["/properties/DBSubnetGroupName"]
	}`

	tests := []struct {
		name         string
		awsType      string
		resourceType string
		resourceName string
		schema       string
		current      map[string]any
		desired      map[string]any
	}{
		{
			name:         "log group with reordered tags and an empty object",
			awsType:      "AWS::Logs::LogGroup",
			resourceType: "AWS.Logs/LogGroup",
			resourceName: "my-log-group",
			schema:       logGroupSchema,
			current: map[string]any{
				"LogGroupName":         "my-log-group",
				"RetentionInDays":      7,
				"DataProtectionPolicy": map[string]any{},
				"Arn":                  "arn:aws:logs:us-west-2:123456789012:log-group:my-log-group:*",
				"Tags":                 []any{map[string]any{"Key": "b", "Value": "2"}, map[string]any{"Key": "a", "Value": "1"}},
			},
			desired: map[string]any{
				"LogGroupName":    "my-log-group",
				"RetentionInDays": 7,
				"Tags":            []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "b", "Value": "2"}},
			},
		},
		{
			name:         "DB subnet group with a mixed-case name and reordered subnets",
			awsType:      "AWS::RDS::DBSubnetGroup",
			resourceType: "AWS.RDS/DBSubnetGroup",
			resourceName: "app-db",
			schema:       dbSubnetGroupSchema,
			current: map[string]any{
				"DBSubnetGroupName":        "app-db",
				"DBSubnetGroupDescription": "db",
				"SubnetIds":                []any{"subnet-b", "subnet-a"},
			},
			desired: map[string]any{
				"DBSubnetGroupName":        "App-DB",
				"DBSubnetGroupDescription": "db",
				"SubnetIds":                []any{"subnet-a", "subnet-b"},
			},
		},
	}

	collectionPath := func(resourceType string) string {
		return "/planes/aws/aws/accounts/1234567/regions/us-west-2/providers/" + resourceType
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testOptions := setupTest(t)
			testOptions.AWSCloudFormationClient.EXPECT().DescribeType(gomock.Any(), gomock.Any(), gomock.Any()).Return(
				&cloudformation.DescribeTypeOutput{TypeName: aws.String(tt.awsType), Schema: aws.String(tt.schema)}, nil)

			currentBytes, err := json.Marshal(tt.current)
			require.NoError(t, err)
			testOptions.AWSCloudControlClient.EXPECT().GetResource(gomock.Any(), gomock.Any(), gomock.Any()).Return(
				&cloudcontrol.GetResourceOutput{
					ResourceDescription: &types.ResourceDescription{Properties: aws.String(string(currentBytes))},
				}, nil)

			body, err := json.Marshal(map[string]any{"properties": tt.desired})
			require.NoError(t, err)

			controller, err := newTestPutController(testOptions.ControllerOptions(), testOptions.Clients())
			require.NoError(t, err)
			request, err := http.NewRequest(http.MethodPut, collectionPath(tt.resourceType)+"/"+tt.resourceName, bytes.NewBuffer(body))
			require.NoError(t, err)
			withOwner(request)

			ctx := rpctest.NewARMRequestContext(request)
			response, err := controller.Run(ctx, nil, request)
			require.NoError(t, err)

			w := httptest.NewRecorder()
			require.NoError(t, response.Apply(ctx, w, request))
			res := w.Result()
			defer res.Body.Close()
			require.Equal(t, http.StatusOK, res.StatusCode)
		})
	}
}

// Test_UpdateAWSResource_DefaultInListItem redeploys an AWS::MSK::ServerlessCluster, a type AWS can only create and
// delete, with its CloudFormation schema. AWS filled the VPC's default security group into the VpcConfigs item the
// template set with only subnets. An unchanged redeploy calls nothing but GetResource, and a template that drops
// security groups the last deploy set still fails, because AWS can't change them.
func Test_UpdateAWSResource_DefaultInListItem(t *testing.T) {
	schema, err := os.ReadFile("../../../cloudresource/propertypatch/testdata/aws-msk-serverlesscluster.json")
	require.NoError(t, err)
	path := providers + "AWS.MSK/ServerlessCluster/app-kafka"
	vpcConfigs := func(securityGroups ...any) []any {
		item := map[string]any{"SubnetIds": []any{"subnet-a", "subnet-b"}}
		if len(securityGroups) > 0 {
			item["SecurityGroups"] = securityGroups
		}
		return []any{item}
	}
	properties := func(vpc []any) map[string]any {
		return map[string]any{
			"ClusterName":          "orders",
			"VpcConfigs":           vpc,
			"ClientAuthentication": map[string]any{"Sasl": map[string]any{"Iam": map[string]any{"Enabled": true}}},
		}
	}
	withSchema := func(h *harness) controllerFactory {
		return func(opts armrpc_controller.Options, clients ucp_aws.Clients) (armrpc_controller.Controller, error) {
			clients.CloudFormation = &awsfake.CloudFormation{
				Schemas:           map[string]string{serverlessType: string(schema)},
				ProvisioningTypes: map[string]cftypes.ProvisioningType{serverlessType: cftypes.ProvisioningTypeImmutable},
			}
			// A response that returns the cluster may read its broker addresses.
			clients.Kafka = &fakeKafka{out: brokers()}
			return h.putController(opts, clients)
		}
	}
	seed := func(h *harness, lastApplied map[string]any) {
		h.saveRecord(path, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = mskARN
			rec.Properties.LastApplied = lastApplied
		})
		stored := properties(vpcConfigs("sg-default"))
		stored["Arn"] = mskARN
		stored["Tags"] = map[string]any{}
		h.cc.Put(serverlessType, mskARN, stored)
	}

	t.Run("an unchanged redeploy calls nothing in AWS", func(t *testing.T) {
		h := newHarness(t)
		seed(h, properties(vpcConfigs()))

		resp := h.do(withSchema(h), http.MethodPut, path, testOwner, map[string]any{"properties": properties(vpcConfigs())})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("dropping security groups the last deploy set fails", func(t *testing.T) {
		h := newHarness(t)
		seed(h, properties(vpcConfigs("sg-default")))

		resp := h.do(withSchema(h), http.MethodPut, path, testOwner, map[string]any{"properties": properties(vpcConfigs())})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Contains(t, resp.message(), "VpcConfigs")
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})
}

// Test_UpdateAWSResource_MapKeyWithSlash redeploys a resource whose map properties have keys that hold "/" and "~".
// Each key stays one key: an unchanged redeploy, even of a create-only map, calls nothing but GetResource, and a
// changed or removed key is patched at that key.
func Test_UpdateAWSResource_MapKeyWithSlash(t *testing.T) {
	const (
		typeName   = "AWS::Test::Grant"
		identifier = "grant-1"
		schema     = `{
			"typeName": "AWS::Test::Grant",
			"properties": {
				"Name": {"type": "string"},
				"Context": {"type": "object", "patternProperties": {".*": {"type": "string"}}},
				"Labels": {"type": "object"},
				"Config": {}
			},
			"createOnlyProperties": ["/properties/Name", "/properties/Context"],
			"primaryIdentifier": ["/properties/Name"]
		}`
	)
	path := providers + "AWS.Test/Grant/app-grant"
	properties := func(labels map[string]any) map[string]any {
		return map[string]any{
			"Name":    identifier,
			"Context": map[string]any{"tenant/id": "a", "a~1b": "b"},
			"Labels":  labels,
		}
	}
	labels := map[string]any{"team/owner": "web", "cost~center": "42"}
	factory := func(h *harness) controllerFactory {
		return func(opts armrpc_controller.Options, clients ucp_aws.Clients) (armrpc_controller.Controller, error) {
			clients.CloudFormation = &awsfake.CloudFormation{Schemas: map[string]string{typeName: schema}}
			return h.putController(opts, clients)
		}
	}
	seed := func(h *harness) {
		h.saveRecord(path, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = identifier
			rec.Properties.LastApplied = properties(labels)
		})
		h.cc.Put(typeName, identifier, properties(labels))
	}

	t.Run("an unchanged redeploy calls nothing in AWS", func(t *testing.T) {
		h := newHarness(t)
		seed(h)

		resp := h.do(factory(h), http.MethodPut, path, testOwner, map[string]any{"properties": properties(labels)})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("a changed and a removed key are patched at their keys", func(t *testing.T) {
		h := newHarness(t)
		seed(h)

		resp := h.do(factory(h), http.MethodPut, path, testOwner, map[string]any{"properties": properties(map[string]any{"team/owner": "api"})})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		h.finish()

		calls := h.cc.Calls()
		require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls)[:2])
		patch := []map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(calls[1].Document), &patch))
		ops := []string{}
		for _, op := range patch {
			ops = append(ops, op["op"].(string)+" "+op["path"].(string))
		}
		require.ElementsMatch(t, []string{"replace /Labels/team~1owner", "remove /Labels/cost~0center"}, ops)
		require.Equal(t, properties(map[string]any{"team/owner": "api"}), h.cc.Resource(typeName, identifier))
		require.Equal(t, properties(map[string]any{"team/owner": "api"}), h.record(path).Properties.LastApplied)
	})

	t.Run("a legacy unresolved path of a key with ~ doesn't remove a key with /", func(t *testing.T) {
		h := newHarness(t)
		seed(h)
		h.saveRecord(path, func(rec *datamodel.AWSResource) {
			// UCP saved the path of the key a~1b as it is before it escaped keys.
			rec.Properties.LegacyUnresolvedPaths = []string{"Labels/a~1b"}
		})
		outside := map[string]any{"team/owner": "web", "cost~center": "42", "a/b": "set outside Radius"}
		h.cc.Put(typeName, identifier, properties(outside))

		resp := h.do(factory(h), http.MethodPut, path, testOwner, map[string]any{"properties": properties(labels)})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		require.Equal(t, properties(outside), h.cc.Resource(typeName, identifier))
		require.Empty(t, h.record(path).Properties.UnresolvedPaths)
	})

	t.Run("a legacy unresolved path of a key with / doesn't remove a nested key set outside Radius", func(t *testing.T) {
		h := newHarness(t)
		withTenant := map[string]any{"team/owner": "web", "cost~center": "42", "tenant/id": "a"}
		h.saveRecord(path, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = identifier
			rec.Properties.LastApplied = properties(withTenant)
			// UCP saved the path of the key tenant/id as it is before it escaped keys.
			rec.Properties.LegacyUnresolvedPaths = []string{"Labels/tenant/id"}
		})
		outside := map[string]any{"team/owner": "web", "cost~center": "42", "tenant/id": "a", "tenant": map[string]any{"id": "set outside Radius"}}
		h.cc.Put(typeName, identifier, properties(outside))

		resp := h.do(factory(h), http.MethodPut, path, testOwner, map[string]any{"properties": properties(withTenant)})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		require.Equal(t, properties(outside), h.cc.Resource(typeName, identifier))
	})

	t.Run("a legacy unresolved path of an emptied object removes the value Radius set", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(path, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = identifier
			// A failed update from a list to an empty object left the empty object as last applied.
			applied := properties(labels)
			applied["Config"] = map[string]any{}
			rec.Properties.LastApplied = applied
			rec.Properties.LegacyUnresolvedPaths = []string{"Config"}
		})
		stored := properties(labels)
		stored["Config"] = []any{"set by Radius"}
		h.cc.Put(typeName, identifier, stored)

		resp := h.do(factory(h), http.MethodPut, path, testOwner, map[string]any{"properties": properties(labels)})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		h.finish()
		require.Equal(t, properties(labels), h.cc.Resource(typeName, identifier))
	})
}
