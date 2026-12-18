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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/queue"
	queueinmemory "github.com/radius-project/radius/pkg/components/queue/inmemory"
	"github.com/radius-project/radius/pkg/retry"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/backend/controller/awsresources"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	vpcType    = "AWS::EC2::VPC"
	bucketType = "AWS::S3::Bucket"
	dbType     = "AWS::Test::Database"

	// clusterType has an updatable write-only property, MasterUserPassword, and a write-only property AWS cannot change
	// after create, SnapshotIdentifier.
	clusterType = "AWS::Test::Cluster"

	// immutableType is create-and-delete-only, with a write-only Password.
	immutableType = "AWS::Test::Immutable"

	// secretType has an identifier AWS assigns and a write-only SecretString.
	secretType = "AWS::Test::Secret"

	// mixedType has two write-only properties in one object: Auth/Password can be updated, and Auth/Token cannot
	// change after create.
	mixedType = "AWS::Test::Mixed"

	// overlapType is create-and-delete-only, and its write-only properties overlap: Auth/Token is inside Auth.
	overlapType = "AWS::Test::Overlap"

	// brokerType is the part of AWS::AmazonMQ::Broker's schema the create-time-only rule of RabbitMQ users needs.
	brokerType = "AWS::AmazonMQ::Broker"

	providers = "/planes/aws/aws/accounts/1234567/regions/us-west-2/providers/"
	vpcPath   = providers + "AWS.EC2/VPC/app-vpc"
	vpc2Path  = providers + "AWS.EC2/VPC/other-vpc"
	bktPath   = providers + "AWS.S3/Bucket/app-bucket"
	bkt2Path  = providers + "AWS.S3/Bucket/other-bucket"
	dbPath    = providers + "AWS.Test/Database/app-db"

	clusterPath   = providers + "AWS.Test/Cluster/app-cluster"
	immutablePath = providers + "AWS.Test/Immutable/app-immutable"
	secretPath    = providers + "AWS.Test/Secret/app-secret"
	mixedPath     = providers + "AWS.Test/Mixed/app-mixed"
	overlapPath   = providers + "AWS.Test/Overlap/app-overlap"
	brokerPath    = providers + "AWS.AmazonMQ/Broker/app-broker"

	otherOwner = "deploy;/planes/radius/local/resourceGroups/other;;"
	password   = "p@ssw0rd-never-stored"
)

var harnessSchemas = map[string]string{
	credentialType: `{"primaryIdentifier": ["/properties/CredentialId"], "readOnlyProperties": ["/properties/CredentialId"], "writeOnlyProperties": ["/properties/Password"]}`,
	vpcType:        `{"primaryIdentifier": ["/properties/VpcId"], "readOnlyProperties": ["/properties/VpcId"], "createOnlyProperties": ["/properties/CidrBlock"]}`,
	bucketType:     `{"primaryIdentifier": ["/properties/BucketName"], "readOnlyProperties": ["/properties/Arn"], "createOnlyProperties": ["/properties/BucketName"]}`,
	dbType: `{
		"primaryIdentifier": ["/properties/Name"],
		"createOnlyProperties": ["/properties/Name"],
		"writeOnlyProperties": ["/properties/Password", "/properties/Auth/Token", "/properties/Users/*/Secret"]
	}`,
	clusterType: `{
		"primaryIdentifier": ["/properties/Name"],
		"createOnlyProperties": ["/properties/Name", "/properties/SnapshotIdentifier"],
		"writeOnlyProperties": ["/properties/MasterUserPassword", "/properties/SnapshotIdentifier"]
	}`,
	immutableType: `{
		"primaryIdentifier": ["/properties/Name"],
		"createOnlyProperties": ["/properties/Name", "/properties/Size", "/properties/Password"],
		"writeOnlyProperties": ["/properties/Password"],
		"handlers": {"create": {}, "read": {}, "delete": {}}
	}`,
	secretType: `{
		"primaryIdentifier": ["/properties/Id"],
		"readOnlyProperties": ["/properties/Id"],
		"writeOnlyProperties": ["/properties/SecretString"]
	}`,
	mixedType: `{
		"primaryIdentifier": ["/properties/Name"],
		"createOnlyProperties": ["/properties/Name", "/properties/Auth/Token"],
		"writeOnlyProperties": ["/properties/Auth/Password", "/properties/Auth/Token"]
	}`,
	brokerType: `{
		"primaryIdentifier": ["/properties/BrokerName"],
		"createOnlyProperties": ["/properties/BrokerName", "/properties/EngineType"],
		"writeOnlyProperties": ["/properties/EngineVersion", "/properties/Users", "/properties/DataReplicationPrimaryBrokerArn"]
	}`,
	overlapType: `{
		"primaryIdentifier": ["/properties/Name"],
		"createOnlyProperties": ["/properties/Name", "/properties/Auth"],
		"writeOnlyProperties": ["/properties/Auth/Token", "/properties/Auth"],
		"handlers": {"create": {}, "read": {}, "delete": {}}
	}`,
}

var harnessProvisioningTypes = map[string]cftypes.ProvisioningType{
	immutableType: cftypes.ProvisioningTypeImmutable,
	overlapType:   cftypes.ProvisioningTypeImmutable,
}

// harness runs the AWS resource controllers and the backend worker against an in-memory data store, queue, and Cloud
// Control.
type harness struct {
	t     *testing.T
	cc    *awsfake.CloudControl
	db    database.Client
	queue *queueinmemory.Client
	sm    statusmanager.StatusManager

	// key returns the fingerprint key, like aws.Module.FingerprintKey. Tests replace it to change or remove the key.
	key FingerprintKeyFunc

	// native holds the native handlers, and provisioningTypes, when set, replaces harnessProvisioningTypes.
	native            *native.Registry
	provisioningTypes map[string]cftypes.ProvisioningType

	// headers are added to every request.
	headers map[string]string

	// redeliveries is how many times finish delivers again an operation the worker requeues, as the queue does.
	redeliveries int

	// aws, when set, replaces the in-memory Cloud Control and CloudFormation, such as with clients that record or
	// replay AWS's responses.
	aws *ucp_aws.Clients
}

func newHarness(t *testing.T) *harness {
	cc := awsfake.NewCloudControl()
	cc.WriteOnly[credentialType] = []string{"Password"}
	cc.Identifiers[bucketType] = "BucketName"
	cc.Identifiers[dbType] = "Name"
	cc.WriteOnly[dbType] = []string{"Password", "Auth/Token", "Users/*/Secret"}
	cc.Identifiers[clusterType] = "Name"
	cc.WriteOnly[clusterType] = []string{"MasterUserPassword", "SnapshotIdentifier"}
	cc.Identifiers[immutableType] = "Name"
	cc.WriteOnly[immutableType] = []string{"Password"}
	cc.WriteOnly[secretType] = []string{"SecretString"}
	cc.Identifiers[mixedType] = "Name"
	cc.WriteOnly[mixedType] = []string{"Auth"}
	cc.Identifiers[overlapType] = "Name"
	cc.WriteOnly[overlapType] = []string{"Auth"}
	cc.Identifiers[brokerType] = "BrokerName"
	cc.WriteOnly[brokerType] = []string{"EngineVersion", "Users", "DataReplicationPrimaryBrokerArn"}
	db := inmemory.NewClient()
	q := queueinmemory.New(queueinmemory.NewInMemQueue(time.Minute))
	ucp_aws.MinPollInterval, ucp_aws.MaxPollInterval = time.Millisecond, time.Millisecond
	ucp_aws.MinResendInterval, ucp_aws.MaxResendInterval = time.Millisecond, time.Millisecond
	return &harness{t: t, cc: cc, db: db, queue: q, sm: statusmanager.New(db, q, "global"), key: testFingerprintKey}
}

func (h *harness) clients() ucp_aws.Clients {
	if h.aws != nil {
		return *h.aws
	}
	provisioningTypes := harnessProvisioningTypes
	if h.provisioningTypes != nil {
		provisioningTypes = h.provisioningTypes
	}
	return ucp_aws.Clients{CloudControl: h.cc, CloudFormation: &awsfake.CloudFormation{Schemas: harnessSchemas, ProvisioningTypes: provisioningTypes}, Native: h.native}
}

// putController creates the PUT controller with the harness's fingerprint key.
func (h *harness) putController(opts armrpc_controller.Options, clients ucp_aws.Clients) (armrpc_controller.Controller, error) {
	return NewCreateOrUpdateAWSResource(opts, clients, h.key)
}

func (h *harness) options() armrpc_controller.Options {
	return armrpc_controller.Options{DatabaseClient: h.db, StatusManager: h.sm}
}

type response struct {
	status int
	body   map[string]any
	raw    string
}

func (r response) message() string {
	e, _ := r.body["error"].(map[string]any)
	m, _ := e["message"].(string)
	return m
}

func (h *harness) do(factory controllerFactory, method string, path string, owner string, body any) response {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(h.t, err)
		reader = bytes.NewBuffer(b)
	}
	req, err := http.NewRequest(method, path, reader)
	require.NoError(h.t, err)
	req.Host, req.URL.Host, req.URL.Scheme = testHost, testHost, testScheme
	if owner != "" {
		req.Header.Set(sdkclients.AWSResourceOwnerHeader, owner)
	}
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	controller, err := factory(h.options(), h.clients())
	require.NoError(h.t, err)
	ctx := rpctest.NewARMRequestContext(req)
	resp, err := controller.Run(ctx, nil, req)
	if err != nil {
		// The server turns a controller error into a 500.
		return response{status: http.StatusInternalServerError, raw: err.Error(), body: map[string]any{"error": map[string]any{"message": err.Error()}}}
	}
	w := httptest.NewRecorder()
	require.NoError(h.t, resp.Apply(ctx, w, req))
	res := w.Result()
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	require.NoError(h.t, err)
	out := response{status: res.StatusCode, raw: string(raw), body: map[string]any{}}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

func (h *harness) put(path string, properties map[string]any) response {
	return h.do(h.putController, http.MethodPut, path, testOwner, map[string]any{"properties": properties})
}

func (h *harness) putBody(path string, owner string, body map[string]any) response {
	return h.do(h.putController, http.MethodPut, path, owner, body)
}

func (h *harness) delete(path string, owner string) response {
	return h.do(NewDeleteAWSResource, http.MethodDelete, path, owner, nil)
}

func (h *harness) get(path string) response {
	return h.do(NewGetAWSResource, http.MethodGet, path, "", nil)
}

// finish runs every queued operation the way the async worker does, and returns the results.
func (h *harness) finish() []ctrl.Result {
	h.t.Helper()
	results := []ctrl.Result{}
	for {
		msg, err := h.queue.Dequeue(h.t.Context(), queue.QueueClientConfig{})
		if errors.Is(err, queue.ErrMessageNotFound) {
			return results
		}
		require.NoError(h.t, err)
		req := &ctrl.Request{}
		require.NoError(h.t, json.Unmarshal(msg.Data, req))
		armCtx, err := req.ARMRequestContext()
		require.NoError(h.t, err)

		off := execution.NewRuntime(execution.RuntimeOptions{ComponentMode: authz.ModeOff})
		controller, err := awsresources.NewBoundAwaitController(ctrl.Options{DatabaseClient: h.db}, h.clients(), off, armCtx.OperationType.Method)
		require.NoError(h.t, err)
		h.setState(controller, req, v1.ProvisioningStateUpdating)
		result, err := controller.Run(h.t.Context(), req)
		require.NoError(h.t, err)
		h.setState(controller, req, result.ProvisioningState())
		id, err := resources.ParseResource(req.ResourceID)
		require.NoError(h.t, err)
		require.NoError(h.t, h.sm.Update(h.t.Context(), id, req.OperationID, result.ProvisioningState(), nil, result.Error, result.Properties))
		require.NoError(h.t, h.queue.FinishMessage(h.t.Context(), msg))
		results = append(results, result)
		if result.Requeue && h.redeliveries > 0 {
			h.redeliveries--
			require.NoError(h.t, h.queue.Enqueue(h.t.Context(), queue.NewMessage(msg.Data)))
		}
	}
}

// setState sets the record's provisioning state the way the async worker does: only while the operation req still
// owns the record.
func (h *harness) setState(controller ctrl.Controller, req *ctrl.Request, state v1.ProvisioningState) {
	obj, err := h.db.Get(h.t.Context(), req.ResourceID)
	if errors.Is(err, &database.ErrNotFound{}) {
		return
	}
	require.NoError(h.t, err)
	owns, err := controller.(ctrl.OwnershipChecker).OwnsResource(obj, req)
	require.NoError(h.t, err)
	if !owns {
		return
	}
	obj.Data.(map[string]any)["provisioningState"] = string(state)
	require.NoError(h.t, h.db.Save(h.t.Context(), obj, database.WithETag(obj.ETag)))
}

func (h *harness) record(path string) *datamodel.AWSResource {
	h.t.Helper()
	id, err := resources.ParseResource(path)
	require.NoError(h.t, err)
	rec, _, err := records.NewStore(h.db).Get(h.t.Context(), id)
	require.NoError(h.t, err)
	return rec
}

func (h *harness) saveRecord(path string, change func(rec *datamodel.AWSResource)) {
	h.t.Helper()
	id, err := resources.ParseResource(path)
	require.NoError(h.t, err)
	store := records.NewStore(h.db)
	rec, etag, err := store.Get(h.t.Context(), id)
	require.NoError(h.t, err)
	if rec == nil {
		rec = records.NewRecord(id, testOwner)
		rec.SetProvisioningState(v1.ProvisioningStateSucceeded)
	}
	change(rec)
	_, err = store.Save(h.t.Context(), rec, etag)
	require.NoError(h.t, err)
}

func operations(calls []awsfake.Call) []string {
	out := []string{}
	for _, c := range calls {
		out = append(out, c.Operation)
	}
	return out
}

func Test_Put_MetricFilterByAlias_UsesCompositeIdentifier(t *testing.T) {
	const (
		typeName   = "AWS::Logs::MetricFilter"
		alias      = "filter-alias"
		path       = providers + "AWS.Logs/MetricFilter/" + alias
		identifier = "application-logs|404-count"
		schema     = `{"primaryIdentifier":["/properties/LogGroupName","/properties/FilterName"]}`
	)
	for _, tt := range []struct {
		name   string
		exists bool
	}{{"create", false}, {"adopt", true}} {
		t.Run(tt.name, func(t *testing.T) {
			opts := setupTest(t)
			properties := map[string]any{
				"LogGroupName": "application-logs",
				"FilterName":   "404-count",
			}
			opts.AWSCloudFormationClient.EXPECT().DescribeType(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(&cloudformation.DescribeTypeOutput{Schema: aws.String(schema)}, nil)
			var current *cloudcontrol.GetResourceOutput
			var readErr error
			status := http.StatusCreated
			if tt.exists {
				body, err := json.Marshal(properties)
				require.NoError(t, err)
				current = &cloudcontrol.GetResourceOutput{
					ResourceDescription: &cctypes.ResourceDescription{
						Identifier: aws.String(identifier),
						Properties: aws.String(string(body)),
					},
				}
				status = http.StatusOK
			} else {
				readErr = &cctypes.ResourceNotFoundException{}
				opts.AWSCloudControlClient.EXPECT().CreateResource(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, input *cloudcontrol.CreateResourceInput, _ ...func(*cloudcontrol.Options)) (*cloudcontrol.CreateResourceOutput, error) {
						require.Equal(t, typeName, aws.ToString(input.TypeName))
						require.NotEmpty(t, aws.ToString(input.ClientToken))
						var desired map[string]any
						require.NoError(t, json.Unmarshal([]byte(aws.ToString(input.DesiredState)), &desired))
						require.Equal(t, properties, desired)
						return &cloudcontrol.CreateResourceOutput{ProgressEvent: &cctypes.ProgressEvent{
							Identifier: aws.String(identifier), RequestToken: aws.String(testAWSRequestToken),
						}}, nil
					})
			}
			opts.AWSCloudControlClient.EXPECT().GetResource(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, input *cloudcontrol.GetResourceInput, _ ...func(*cloudcontrol.Options)) (*cloudcontrol.GetResourceOutput, error) {
					require.Equal(t, typeName, aws.ToString(input.TypeName))
					require.Equal(t, identifier, aws.ToString(input.Identifier), "the URL alias is not an AWS identifier")
					return current, readErr
				})

			reqBody, err := json.Marshal(map[string]any{"properties": properties})
			require.NoError(t, err)
			req := withOwner(httptest.NewRequest(http.MethodPut, path, bytes.NewReader(reqBody)))
			controller, err := newTestPutController(opts.ControllerOptions(), opts.Clients())
			require.NoError(t, err)
			ctx := rpctest.NewARMRequestContext(req)
			resp, err := controller.Run(ctx, nil, req)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			require.NoError(t, resp.Apply(ctx, w, req))
			require.Equal(t, status, w.Code, w.Body.String())
			var result map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.Equal(t, path, result["id"])
			require.Equal(t, alias, result["name"])
			h := &harness{t: t, db: opts.DatabaseClient}
			require.Equal(t, identifier, h.record(path).Properties.AWSIdentifier)
		})
	}
}

func Test_Put_VPCByAlias_Idempotent(t *testing.T) {
	h := newHarness(t)

	resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	require.Equal(t, vpcPath, resp.body["id"])
	require.Equal(t, "app-vpc", resp.body["name"])
	require.Equal(t, "Provisioning", resp.body["properties"].(map[string]any)["provisioningState"])

	// A second PUT while the create is running gets 409.
	resp = h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
	require.Equal(t, http.StatusConflict, resp.status)
	require.Contains(t, resp.message(), "still running")

	results := h.finish()
	require.Len(t, results, 1)
	require.Nil(t, results[0].Error)
	rec := h.record(vpcPath)
	require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
	require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
	require.Empty(t, rec.Properties.ClientToken)
	require.Equal(t, map[string]any{"CidrBlock": "10.0.0.0/16"}, rec.Properties.LastApplied)
	h.cc.Calls()

	// Redeploying the same template finds the record and changes nothing.
	resp = h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	require.Equal(t, 1, h.cc.Count(vpcType))

	// A change updates the same VPC.
	resp = h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16", "EnableDnsSupport": true})
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls))
	require.Equal(t, "id-1", calls[1].Identifier)
	h.finish()
	require.Equal(t, 1, h.cc.Count(vpcType))
	require.Equal(t, true, h.cc.Resource(vpcType, "id-1")["EnableDnsSupport"])

	// GET by alias reads the record, then AWS.
	resp = h.get(vpcPath)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, "10.0.0.0/16", resp.body["properties"].(map[string]any)["CidrBlock"])
}

func Test_Put_RemovedPropertyIsCleared(t *testing.T) {
	h := newHarness(t)
	h.cc.Put(bucketType, "assets", map[string]any{"BucketName": "assets", "Arn": "arn", "SetOutsideRadius": "x"})

	// Taking over a bucket by its identifier property: no record yet, so nothing is cleared.
	resp := h.put(bktPath, map[string]any{"BucketName": "assets", "VersioningConfiguration": map[string]any{"Status": "Enabled"}, "Tags": []any{"a"}})
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	h.finish()
	require.Equal(t, "assets", h.record(bktPath).Properties.AWSIdentifier)
	h.cc.Calls()

	// Removing properties Radius set clears them. A property set outside Radius stays.
	resp = h.put(bktPath, map[string]any{"BucketName": "assets"})
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls))
	require.Contains(t, calls[1].Document, `"op":"remove","path":"/VersioningConfiguration"`)
	require.Contains(t, calls[1].Document, `"op":"remove","path":"/Tags"`)
	require.NotContains(t, calls[1].Document, "SetOutsideRadius")
	h.finish()
	require.Equal(t, map[string]any{"BucketName": "assets", "Arn": "arn", "SetOutsideRadius": "x"}, h.cc.Resource(bucketType, "assets"))
}

func Test_Put_NoChangeSavesLastApplied(t *testing.T) {
	h := newHarness(t)
	h.saveRecord(bktPath, func(rec *datamodel.AWSResource) {
		rec.Properties.AWSIdentifier = "assets"
		rec.Properties.LastApplied = map[string]any{"BucketName": "assets"}
	})
	h.cc.Put(bucketType, "assets", map[string]any{"BucketName": "assets", "Versioning": "on"})

	// The template starts setting a property that already matches AWS: no AWS call, but Radius now owns it.
	resp := h.put(bktPath, map[string]any{"BucketName": "assets", "Versioning": "on"})
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	require.Equal(t, map[string]any{"BucketName": "assets", "Versioning": "on"}, h.record(bktPath).Properties.LastApplied)

	// So removing it later clears it.
	resp = h.put(bktPath, map[string]any{"BucketName": "assets"})
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	require.Contains(t, h.cc.Calls()[1].Document, `"op":"remove","path":"/Versioning"`)
}

func Test_Put_RemovedCreateOnlyProperty(t *testing.T) {
	h := newHarness(t)
	h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
		rec.Properties.AWSIdentifier = "vpc-1"
		rec.Properties.LastApplied = map[string]any{"CidrBlock": "10.0.0.0/16"}
	})
	h.cc.Put(vpcType, "vpc-1", map[string]any{"VpcId": "vpc-1", "CidrBlock": "10.0.0.0/16"})

	resp := h.put(vpcPath, map[string]any{})
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	require.Contains(t, resp.message(), "CidrBlock")
	require.NotContains(t, resp.message(), "10.0.0.0/16")
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
}

func Test_Put_DeletedOutsideRadiusIsCreatedAgain(t *testing.T) {
	h := newHarness(t)
	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	h.finish()
	h.cc.Remove(vpcType, "id-1")

	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	h.finish()
	require.Equal(t, "id-2", h.record(vpcPath).Properties.AWSIdentifier)
	require.Equal(t, 1, h.cc.Count(vpcType))
}

func Test_Put_Name(t *testing.T) {
	t.Run("takes over an existing resource", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Put(vpcType, "vpc-console", map[string]any{"VpcId": "vpc-console", "CidrBlock": "10.0.0.0/16"})
		resp := h.putBody(vpcPath, testOwner, map[string]any{"name": "vpc-console", "properties": map[string]any{"CidrBlock": "10.0.0.0/16"}})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, "vpc-console", h.record(vpcPath).Properties.AWSIdentifier)

		// A different name for the same alias is rejected.
		resp = h.putBody(vpcPath, testOwner, map[string]any{"name": "vpc-other", "properties": map[string]any{"CidrBlock": "10.0.0.0/16"}})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "vpc-console")
	})

	t.Run("that AWS does not have is rejected", func(t *testing.T) {
		h := newHarness(t)
		resp := h.putBody(vpcPath, testOwner, map[string]any{"name": "vpc-typo", "properties": map[string]any{"CidrBlock": "10.0.0.0/16"}})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Contains(t, resp.message(), "vpc-typo")
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		require.Nil(t, h.record(vpcPath))
	})

	t.Run("that matches the identifier property creates the resource", func(t *testing.T) {
		h := newHarness(t)
		resp := h.putBody(bktPath, testOwner, map[string]any{"name": "assets", "properties": map[string]any{"BucketName": "assets"}})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		h.finish()
		require.Equal(t, 1, h.cc.Count(bucketType))
	})

	t.Run("that is not a string is rejected", func(t *testing.T) {
		h := newHarness(t)
		resp := h.putBody(vpcPath, testOwner, map[string]any{"name": 1, "properties": map[string]any{}})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	})
}

func Test_Put_IdentifierHeldByAnotherAlias(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)

		// The first create is still running, and its identifier is already on the record.
		resp := h.put(bkt2Path, map[string]any{"BucketName": "assets"})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "app-bucket")

		h.finish()
		resp = h.put(bkt2Path, map[string]any{"BucketName": "assets"})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Equal(t, 1, h.cc.Count(bucketType))
	})

	t.Run("create while AWS does not have the resource yet", func(t *testing.T) {
		h := newHarness(t)
		// The first create has not reached AWS yet, but its record has the identifier.
		h.saveRecord(bktPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "assets"
			rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
		resp := h.put(bkt2Path, map[string]any{"BucketName": "assets"})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "app-bucket")
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		require.Nil(t, h.record(bkt2Path))
	})

	t.Run("take over by name of a VPC another alias created", func(t *testing.T) {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.finish()
		resp := h.putBody(vpc2Path, testOwner, map[string]any{"name": "id-1", "properties": map[string]any{"CidrBlock": "10.0.0.0/16"}})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "app-vpc")
		require.Nil(t, h.record(vpc2Path))
	})
}

func Test_Owner(t *testing.T) {
	h := newHarness(t)

	resp := h.putBody(vpcPath, "", map[string]any{"properties": map[string]any{}})
	require.Equal(t, http.StatusBadRequest, resp.status)
	require.Contains(t, resp.message(), sdkclients.AWSResourceOwnerHeader)
	resp = h.delete(vpcPath, "")
	require.Equal(t, http.StatusBadRequest, resp.status)
	require.Empty(t, h.cc.Calls())

	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	h.finish()
	h.cc.Calls()

	// Another owner, such as the same app deployed to another environment, cannot change or delete it.
	resp = h.putBody(vpcPath, otherOwner, map[string]any{"properties": map[string]any{"CidrBlock": "10.0.0.0/16"}})
	require.Equal(t, http.StatusConflict, resp.status)
	require.Contains(t, resp.message(), testOwner)
	resp = h.delete(vpcPath, otherOwner)
	require.Equal(t, http.StatusConflict, resp.status)
	require.Empty(t, h.cc.Calls())

	// Owners are compared ignoring case.
	resp = h.putBody(vpcPath, strings.ToUpper(testOwner), map[string]any{"properties": map[string]any{"CidrBlock": "10.0.0.0/16"}})
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
}

func Test_Put_AliasWithSlash(t *testing.T) {
	h := newHarness(t)
	resp := h.put(providers+"AWS.EC2/VPC/a%2Fb", map[string]any{})
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	require.Contains(t, resp.message(), "must not contain '/'")
}

func Test_Put_InvalidBody(t *testing.T) {
	h := newHarness(t)
	req, err := http.NewRequest(http.MethodPut, vpcPath, strings.NewReader("{"))
	require.NoError(t, err)
	req.Header.Set(sdkclients.AWSResourceOwnerHeader, testOwner)
	controller, err := newTestPutController(h.options(), h.clients())
	require.NoError(t, err)
	resp, err := controller.Run(rpctest.NewARMRequestContext(req), nil, req)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	require.NoError(t, resp.Apply(t.Context(), w, req))
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func Test_WriteOnlyValuesAreNeverStored(t *testing.T) {
	h := newHarness(t)
	properties := map[string]any{
		"Name":     "db",
		"Password": password,
		"Auth":     map[string]any{"Token": password, "Mode": "token"},
		"Users":    []any{map[string]any{"Name": "u", "Secret": password}},
	}

	// The pending values saved before AWS is called, the operation, and the response.
	resp := h.put(dbPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	require.NotContains(t, resp.raw, password)
	h.requireNotStored()
	pending := h.record(dbPath).Properties.PendingLastApplied
	require.Equal(t, map[string]any{"Name": "db", "Auth": map[string]any{"Mode": "token"}, "Users": []any{map[string]any{"Name": "u"}}}, pending)

	// The last-applied properties after AWS succeeds.
	h.finish()
	h.requireNotStored()
	require.Equal(t, pending, h.record(dbPath).Properties.LastApplied)

	// An update in progress.
	properties["Auth"] = map[string]any{"Token": password, "Mode": "other"}
	resp = h.put(dbPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	require.NotContains(t, resp.raw, password)
	h.requireNotStored()
	h.finish()
	h.requireNotStored()
}

// requireNotStored checks that no record, operation status, or queued message holds the password.
func (h *harness) requireNotStored() {
	h.t.Helper()
	for _, rt := range []string{"AWS.Test/Database"} {
		result, err := h.db.Query(h.t.Context(), database.Query{RootScope: "/planes/aws/aws/accounts/1234567/regions/us-west-2", ResourceType: rt})
		require.NoError(h.t, err)
		require.NotEmpty(h.t, result.Items)
		for _, item := range result.Items {
			raw, err := json.Marshal(item.Data)
			require.NoError(h.t, err)
			require.NotContains(h.t, string(raw), password)
		}
	}
	result, err := h.db.Query(h.t.Context(), database.Query{RootScope: "/planes/aws/aws", ScopeRecursive: true, ResourceType: "System.AWS/operationStatuses"})
	require.NoError(h.t, err)
	for _, item := range result.Items {
		raw, err := json.Marshal(item.Data)
		require.NoError(h.t, err)
		require.NotContains(h.t, string(raw), password)
	}
}

func Test_Update_FailurePaths(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets", "A": "1"}).status)
		h.finish()
		h.cc.Calls()
		return h
	}
	previous := map[string]any{"BucketName": "assets", "A": "1"}

	t.Run("AWS rejects the update call", func(t *testing.T) {
		h := setup(t)
		h.cc.Errors["UpdateResource"] = awsError(&smithy.GenericAPIError{Code: "ValidationException", Message: "bad", Fault: smithy.FaultClient})
		resp := h.put(bktPath, map[string]any{"BucketName": "assets", "A": "2"})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		rec := h.record(bktPath)
		require.Equal(t, previous, rec.Properties.LastApplied)
		require.Nil(t, rec.Properties.PendingLastApplied)
	})

	// AWS applies the update, and the response is lost on the way back. The outcome is unknown, so Radius owns the
	// pending properties, and a later deploy that omits Tags clears them.
	t.Run("the update response is lost", func(t *testing.T) {
		h := setup(t)
		h.cc.LostResponses = map[string]error{"UpdateResource": errors.New("connection reset")}
		tags := []any{map[string]any{"Key": "team", "Value": "a"}}
		resp := h.put(bktPath, map[string]any{"BucketName": "assets", "A": "1", "Tags": tags})
		require.Equal(t, http.StatusInternalServerError, resp.status, resp.raw)
		require.Equal(t, tags, h.cc.Resource(bucketType, "assets")["Tags"], "AWS applied the update")
		rec := h.record(bktPath)
		require.Equal(t, map[string]any{"BucketName": "assets", "A": "1", "Tags": tags}, rec.Properties.LastApplied)
		require.Nil(t, rec.Properties.PendingLastApplied)
		require.False(t, records.IsRunning(rec))

		h.cc.Calls()
		resp = h.put(bktPath, map[string]any{"BucketName": "assets", "A": "1"})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls))
		require.Contains(t, calls[1].Document, `"op":"remove","path":"/Tags"`)
		h.finish()
		require.NotContains(t, h.cc.Resource(bucketType, "assets"), "Tags")
	})

	t.Run("AWS reports the update failed", func(t *testing.T) {
		h := setup(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets", "A": "2"}).status)
		// The pending values are saved before AWS finishes, and the previous ones stay.
		rec := h.record(bktPath)
		require.Equal(t, map[string]any{"BucketName": "assets", "A": "2"}, rec.Properties.PendingLastApplied)
		require.Equal(t, previous, rec.Properties.LastApplied)

		results := h.finish()
		require.Equal(t, v1.CodeInvalid, results[0].Error.Code)
		// Cloud Control doesn't roll back a failed update, so AWS may have applied part of it: its values are kept as
		// possibly applied, and a later deploy that leaves one out clears it.
		rec = h.record(bktPath)
		require.Equal(t, map[string]any{"BucketName": "assets", "A": "2"}, rec.Properties.LastApplied)
		require.Equal(t, []string{"A"}, rec.Properties.UnresolvedPaths)
		require.Nil(t, rec.Properties.PendingLastApplied)
		require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())

		// A retry works.
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets", "A": "2"}).status)
		h.finish()
		require.Equal(t, map[string]any{"BucketName": "assets", "A": "2"}, h.record(bktPath).Properties.LastApplied)
	})

	t.Run("UCP stops after AWS accepted the update and before queuing it", func(t *testing.T) {
		h := setup(t)
		h.sm = failingQueue{h.sm}
		require.Equal(t, http.StatusInternalServerError, h.put(bktPath, map[string]any{"BucketName": "assets", "A": "2"}).status)
		rec := h.record(bktPath)
		require.NotEmpty(t, rec.Properties.RequestToken)
		require.Equal(t, previous, rec.Properties.LastApplied)
		h.sm = statusmanager.New(h.db, h.queue, "global")
		h.cc.Calls()

		// The retry polls the request AWS accepted instead of sending the update again.
		resp := h.put(bktPath, map[string]any{"BucketName": "assets", "A": "2"})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Empty(t, h.cc.Calls())
		h.finish()
		rec = h.record(bktPath)
		require.Equal(t, map[string]any{"BucketName": "assets", "A": "2"}, rec.Properties.LastApplied)
		require.Empty(t, rec.Properties.RequestToken)
	})

	t.Run("a stale update is resumed and a fresh one blocks", func(t *testing.T) {
		h := setup(t)
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets", "A": "2"}).status)
		// The queued message is lost, so nothing polls the update.
		_, err := h.queue.Dequeue(t.Context(), queue.QueueClientConfig{})
		require.NoError(t, err)

		require.Equal(t, http.StatusConflict, h.delete(bktPath, testOwner).status)

		defer func() { records.Now = time.Now }()
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
		// A DELETE resumes the update and asks the caller to retry.
		resp := h.delete(bktPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "interrupted update")
		records.Now = time.Now
		h.finish()
		require.Equal(t, map[string]any{"BucketName": "assets", "A": "2"}, h.record(bktPath).Properties.LastApplied)
	})
}

// failingQueue is a status manager whose queue is down.
type failingQueue struct {
	statusmanager.StatusManager
}

func (f failingQueue) QueueAsyncOperation(ctx context.Context, sCtx *v1.ARMRequestContext, options statusmanager.QueueOperationOptions) error {
	return errors.New("queue is down")
}

func (h *harness) withFailingQueue() { h.sm = failingQueue{h.sm} }

func Test_Create_FailurePaths(t *testing.T) {
	// A client fault on the first attempt, with a client token this request generated, means AWS did nothing.
	for name, rejection := range map[string]struct {
		err    error
		status int
	}{
		"invalid":   {awsError(&smithy.GenericAPIError{Code: "ValidationException", Message: "bad", Fault: smithy.FaultClient}), http.StatusBadRequest},
		"throttled": {throttled(), http.StatusTooManyRequests},
	} {
		t.Run("AWS rejects the first attempt: "+name, func(t *testing.T) {
			h := newHarness(t)
			h.cc.Errors["CreateResource"] = rejection.err
			resp := h.put(vpcPath, map[string]any{"CidrBlock": "bad"})
			require.Equal(t, rejection.status, resp.status, resp.raw)
			require.Nil(t, h.record(vpcPath))
		})
	}

	// A client fault on a replay, such as throttling, does not show that the original create failed, so the record and
	// its client token are kept.
	t.Run("AWS throttles a resumed create", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Errors["CreateResource"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		token := h.record(vpcPath).Properties.ClientToken
		require.NotEmpty(t, token)

		h.cc.Errors["CreateResource"] = throttled()
		h.cc.Calls()
		resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusTooManyRequests, resp.status, resp.raw)
		require.Contains(t, resp.message(), "Rate exceeded")
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource"}, operations(calls))
		require.Equal(t, token, calls[0].ClientToken)
		rec := h.record(vpcPath)
		require.NotNil(t, rec)
		require.Equal(t, token, rec.Properties.ClientToken)
		require.False(t, records.IsRunning(rec))

		// The next deploy sends the create again with the same token.
		delete(h.cc.Errors, "CreateResource")
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		require.Equal(t, token, h.cc.Calls()[0].ClientToken)
		h.finish()
		require.Equal(t, 1, h.cc.Count(vpcType))
	})

	t.Run("AWS reports the create failed", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNotStabilized
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		results := h.finish()
		require.Equal(t, v1.CodeInternal, results[0].Error.Code)
		require.NotNil(t, h.record(vpcPath).Properties.UnconfirmedCreate, "AWS may have made the VPC")
	})

	t.Run("the create call fails in a way AWS may have accepted it", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Errors["CreateResource"] = errors.New("connection reset")
		resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusInternalServerError, resp.status)
		rec := h.record(vpcPath)
		token := rec.Properties.ClientToken
		require.NotEmpty(t, token)
		require.Equal(t, v1.ProvisioningStateAccepted, rec.ProvisioningState())

		// The retry sends the create again with the same client token.
		delete(h.cc.Errors, "CreateResource")
		h.cc.Calls()
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource"}, operations(calls))
		require.Equal(t, token, calls[0].ClientToken)
		h.finish()
		require.Equal(t, 1, h.cc.Count(vpcType))
	})

	t.Run("UCP stops after AWS accepted the create and before saving its request", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.Properties.PendingOperation = records.OperationCreate
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
		// AWS accepted the first attempt.
		_, err := h.cc.CreateResource(t.Context(), &cloudcontrol.CreateResourceInput{
			TypeName: aws.String(vpcType), DesiredState: aws.String(`{"CidrBlock":"10.0.0.0/16"}`), ClientToken: aws.String("6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"),
		})
		require.NoError(t, err)
		h.cc.Calls()

		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.finish()
		require.Equal(t, 1, h.cc.Count(vpcType))
		rec := h.record(vpcPath)
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.ClientToken)
	})

	t.Run("UCP stops after AWS accepted the create and before queuing it", func(t *testing.T) {
		h := newHarness(t)
		h.withFailingQueue()
		require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.sm = statusmanager.New(h.db, h.queue, "global")
		h.cc.Calls()

		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		require.Empty(t, h.cc.Calls())
		h.finish()
		require.Equal(t, 1, h.cc.Count(vpcType))
		require.Equal(t, "id-1", h.record(vpcPath).Properties.AWSIdentifier)
	})

	t.Run("a stale operation with no request is cleared", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(bktPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "assets"
			rec.Properties.LastApplied = map[string]any{"BucketName": "assets"}
			rec.Properties.PendingLastApplied = map[string]any{"BucketName": "assets", "A": "1"}
			rec.Properties.PendingOperation = records.OperationUpdate
			rec.SetProvisioningState(v1.ProvisioningStateUpdating)
		})
		h.cc.Put(bucketType, "assets", map[string]any{"BucketName": "assets"})
		defer func() { records.Now = time.Now }()
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
		resp := h.put(bktPath, map[string]any{"BucketName": "assets"})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Nil(t, h.record(bktPath).Properties.PendingLastApplied)
	})
}

func Test_Delete(t *testing.T) {
	t.Run("no record", func(t *testing.T) {
		h := newHarness(t)
		require.Equal(t, http.StatusNoContent, h.delete(vpcPath, testOwner).status)
		require.Empty(t, h.cc.Calls())
	})

	t.Run("record without an identifier", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {})
		require.Equal(t, http.StatusNoContent, h.delete(vpcPath, testOwner).status)
		require.Empty(t, h.cc.Calls())
		require.Nil(t, h.record(vpcPath))
	})

	t.Run("resource AWS no longer has", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) { rec.Properties.AWSIdentifier = "vpc-gone" })
		require.Equal(t, http.StatusNoContent, h.delete(vpcPath, testOwner).status)
		require.Nil(t, h.record(vpcPath))
	})

	t.Run("deletes by the record's identifier", func(t *testing.T) {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.finish()
		h.cc.Calls()

		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"DeleteResource"}, operations(calls))
		require.Equal(t, "id-1", calls[0].Identifier)
		require.Equal(t, v1.ProvisioningStateDeleting, h.record(vpcPath).ProvisioningState())

		h.finish()
		require.Nil(t, h.record(vpcPath))
		require.Zero(t, h.cc.Count(vpcType))
	})

	// The alias app-bucket manages the bucket assets, and an unrelated bucket is named app-bucket. Once the alias is
	// deleted, it has no record: a repeated DELETE returns 204 and a GET 404, and neither reads or deletes app-bucket.
	t.Run("after the alias is deleted", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Put(bucketType, "app-bucket", map[string]any{"BucketName": "app-bucket"})
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
		h.finish()
		require.Equal(t, http.StatusAccepted, h.delete(bktPath, testOwner).status)
		h.finish()
		require.Nil(t, h.record(bktPath))
		require.Nil(t, h.cc.Resource(bucketType, "assets"))
		h.cc.Calls()

		for _, owner := range []string{testOwner, otherOwner} {
			resp := h.delete(bktPath, owner)
			require.Equal(t, http.StatusNoContent, resp.status, resp.raw)
		}
		require.Equal(t, http.StatusNotFound, h.get(bktPath).status)
		require.Empty(t, h.cc.Calls())
		require.NotNil(t, h.cc.Resource(bucketType, "app-bucket"), "the unrelated bucket is left alone")

		// Another owner can deploy the alias again.
		resp := h.putBody(bktPath, otherOwner, map[string]any{"properties": map[string]any{"BucketName": "assets"}})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		h.finish()
		rec := h.record(bktPath)
		require.Equal(t, otherOwner, rec.Properties.Owner)
		require.Equal(t, "assets", rec.Properties.AWSIdentifier)
	})

	// Removing the record uses the ETag the DELETE read it with, so it never removes a record another request saved
	// meanwhile.
	t.Run("removing the record loses a race", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {})
		h.failSavesAfter(0, &database.ErrConcurrency{})
		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "at the same time")
		require.NotNil(t, h.record(vpcPath))
	})

	t.Run("AWS reports the delete failed", func(t *testing.T) {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.finish()
		h.cc.FailNext = cctypes.HandlerErrorCodeResourceConflict
		require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
		results := h.finish()
		require.Equal(t, v1.CodeInvalid, results[0].Error.Code)
		rec := h.record(vpcPath)
		require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
	})

	t.Run("AWS error", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) { rec.Properties.AWSIdentifier = "vpc-1" })
		h.cc.Errors["DeleteResource"] = awsError(&smithy.GenericAPIError{Code: "AccessDenied", Message: "no", Fault: smithy.FaultClient})
		require.Equal(t, http.StatusBadRequest, h.delete(vpcPath, testOwner).status)
		require.NotNil(t, h.record(vpcPath))
	})
}

func (r response) code() string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

// Test_failureResponse_RequestStatus checks that a Cloud Control request AWS failed is answered by the fault it
// reports: 429 with Throttled when AWS limited the rate of calls, 400 when the request caused the failure, and 500
// only when AWS itself failed.
func Test_failureResponse_RequestStatus(t *testing.T) {
	id := resources.MustParse(vpcPath)
	for _, tt := range []struct {
		status *ucp_aws.RequestStatus
		want   int
		code   string
	}{
		{&ucp_aws.RequestStatus{Code: "Throttling", Message: "Rate exceeded"}, http.StatusTooManyRequests, v1.CodeThrottled},
		{&ucp_aws.RequestStatus{Code: "InvalidRequest", Message: "bad RedriveAllowPolicy"}, http.StatusBadRequest, v1.CodeInvalid},
		{&ucp_aws.RequestStatus{Code: "UnauthorizedTaggingOperation", Message: "no tag permission"}, http.StatusBadRequest, v1.CodeInvalid},
		{&ucp_aws.RequestStatus{Code: "InternalFailure", Message: "AWS failed"}, http.StatusInternalServerError, v1.CodeInternal},
	} {
		t.Run(tt.status.Code, func(t *testing.T) {
			w := httptest.NewRecorder()
			require.NoError(t, failureResponse(id, tt.status).Apply(t.Context(), w, httptest.NewRequest(http.MethodGet, "/", nil)))
			got := response{status: w.Code, body: map[string]any{}}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got.body))
			require.Equal(t, tt.want, got.status)
			require.Equal(t, tt.code, got.code())
		})
	}
}

// Test_Get checks that a GET with no record returns 404 with the no-record code, and a GET of a record whose AWS
// resource is not there returns 404 with NotFound, so a caller can tell them apart.
func Test_Get(t *testing.T) {
	h := newHarness(t)
	resp := h.get(vpcPath)
	require.Equal(t, http.StatusNotFound, resp.status)
	require.Equal(t, sdkclients.AWSResourceNoRecordCode, resp.code())
	require.Contains(t, resp.message(), "UCP has no record of the AWS resource")
	require.Empty(t, h.cc.Calls())

	h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {})
	resp = h.get(vpcPath)
	require.Equal(t, http.StatusNotFound, resp.status)
	require.Equal(t, v1.CodeNotFound, resp.code())

	h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) { rec.Properties.AWSIdentifier = "vpc-1" })
	resp = h.get(vpcPath)
	require.Equal(t, http.StatusNotFound, resp.status)
	require.Equal(t, v1.CodeNotFound, resp.code())

	h.cc.Errors["GetResource"] = awsError(&smithy.GenericAPIError{Code: "InternalFailure", Message: "unavailable", Fault: smithy.FaultServer})
	require.Equal(t, http.StatusInternalServerError, h.get(vpcPath).status)
}

func Test_ReadAndSaveErrors(t *testing.T) {
	t.Run("reading the record fails", func(t *testing.T) {
		h := newHarness(t)
		h.db = brokenDB{Client: h.db}
		for _, run := range []func() response{
			func() response { return h.put(vpcPath, map[string]any{}) },
			func() response { return h.delete(vpcPath, testOwner) },
			func() response { return h.get(vpcPath) },
		} {
			require.Equal(t, http.StatusInternalServerError, run().status)
		}
		require.Empty(t, h.cc.Calls())
	})

	t.Run("searching the records fails", func(t *testing.T) {
		h := newHarness(t)
		h.db = brokenDB{Client: h.db, query: true}
		require.Equal(t, http.StatusInternalServerError, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("reading AWS fails", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Errors["GetResource"] = awsError(&smithy.GenericAPIError{Code: "InternalFailure", Message: "unavailable", Fault: smithy.FaultServer})
		require.Equal(t, http.StatusInternalServerError, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
		require.Nil(t, h.record(bktPath))
	})
}

// brokenDB fails every read, or every query when query is set.
type brokenDB struct {
	database.Client
	query bool
}

func (b brokenDB) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	if b.query {
		return b.Client.Get(ctx, id, options...)
	}
	return nil, errors.New("database is down")
}

func (b brokenDB) Query(ctx context.Context, query database.Query, options ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	return nil, errors.New("database is down")
}

func Test_MustResume(t *testing.T) {
	rec := &datamodel.AWSResource{}
	require.False(t, mustResume(rec))
	rec.Properties.RequestToken = "t"
	require.True(t, mustResume(rec))
	rec.SetProvisioningState(v1.ProvisioningStateUpdating)
	rec.SystemData.LastModifiedAt = time.Now().UTC().Format(time.RFC3339Nano)
	require.False(t, mustResume(rec))
}

// throttled returns the ThrottlingException Cloud Control returns, which the SDK models as a client fault.
func throttled() error {
	return &smithy.OperationError{ServiceID: "CloudControl", OperationName: "CreateResource", Err: &smithyhttp.ResponseError{Err: &cctypes.ThrottlingException{Message: aws.String("Rate exceeded")}}}
}

// awsError wraps an API error the way the AWS SDK returns it.
func awsError(err *smithy.GenericAPIError) error {
	return &smithy.OperationError{ServiceID: "CloudControl", OperationName: "Op", Err: &smithyhttp.ResponseError{Err: err}}
}

// saveFailingDB fails saves of AWS resource records after the first allow saves.
type saveFailingDB struct {
	database.Client
	allow *int
	err   error
}

func (s saveFailingDB) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if strings.Contains(strings.ToLower(obj.ID), "/providers/aws.") && !strings.Contains(strings.ToLower(obj.ID), "operationstatuses") {
		if *s.allow <= 0 {
			return s.err
		}
		*s.allow--
	}
	return s.Client.Save(ctx, obj, options...)
}

func (s saveFailingDB) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	if *s.allow <= 0 {
		return s.err
	}
	return s.Client.Delete(ctx, id, options...)
}

func (h *harness) failSavesAfter(n int, err error) {
	h.db = saveFailingDB{Client: h.db, allow: &n, err: err}
}

func Test_SaveFailures(t *testing.T) {
	down := errors.New("database is down")

	t.Run("saving a new record before the create", func(t *testing.T) {
		h := newHarness(t)
		h.failSavesAfter(0, down)
		require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		require.Empty(t, operations(h.cc.Calls()))
	})

	t.Run("another first deploy of the alias saves first", func(t *testing.T) {
		h := newHarness(t)
		h.failSavesAfter(0, &database.ErrConcurrency{})
		resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "at the same time")
		require.Empty(t, operations(h.cc.Calls()))
	})

	t.Run("saving the request AWS accepted", func(t *testing.T) {
		h := newHarness(t)
		h.failSavesAfter(1, down)
		resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusInternalServerError, resp.status)
		require.Contains(t, resp.raw, "Deploy again to continue it")
	})

	t.Run("marking the operation in progress", func(t *testing.T) {
		h := newHarness(t)
		h.failSavesAfter(2, down)
		// The worker marks the record in progress itself, so the PUT still succeeds.
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	})

	setupAfter := func(t *testing.T, saves int) *harness {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
		h.finish()
		h.failSavesAfter(saves, down)
		return h
	}
	setup := func(t *testing.T) *harness { return setupAfter(t, 0) }

	t.Run("saving the last-applied properties when nothing changed", func(t *testing.T) {
		h := setup(t)
		require.Equal(t, http.StatusInternalServerError, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
	})

	t.Run("saving pending values before an update", func(t *testing.T) {
		h := setup(t)
		h.cc.Calls()
		require.Equal(t, http.StatusInternalServerError, h.put(bktPath, map[string]any{"BucketName": "assets", "A": "1"}).status)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("removing the record of a resource AWS no longer has", func(t *testing.T) {
		// The reservation saves; removing the record fails.
		h := setupAfter(t, 1)
		h.cc.Remove(bucketType, "assets")
		resp := h.delete(bktPath, testOwner)
		require.Equal(t, http.StatusInternalServerError, resp.status)
		require.Contains(t, resp.raw, "Delete again")
	})

	t.Run("reserving the delete", func(t *testing.T) {
		h := setup(t)
		h.cc.Calls()
		require.Equal(t, http.StatusInternalServerError, h.delete(bktPath, testOwner).status)
		require.Empty(t, h.cc.Calls(), "AWS is not called before the reservation is saved")
	})

	t.Run("saving the delete AWS accepted", func(t *testing.T) {
		h := setupAfter(t, 1)
		require.Equal(t, http.StatusInternalServerError, h.delete(bktPath, testOwner).status)
	})

	t.Run("clearing a stale operation", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(bktPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "assets"
			rec.SetProvisioningState(v1.ProvisioningStateUpdating)
		})
		defer func() { records.Now = time.Now }()
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
		h.failSavesAfter(0, down)
		require.Equal(t, http.StatusInternalServerError, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
	})

	t.Run("resuming an operation", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(bktPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "assets"
			rec.Properties.RequestToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
		h.failSavesAfter(0, down)
		require.Equal(t, http.StatusInternalServerError, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
	})
}

func Test_ResumeDelete(t *testing.T) {
	h := newHarness(t)
	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	h.finish()
	require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
	// The queued message is lost, so nothing polls the delete.
	_, err := h.queue.Dequeue(t.Context(), queue.QueueClientConfig{})
	require.NoError(t, err)

	defer func() { records.Now = time.Now }()
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	h.cc.Calls()
	resp := h.delete(vpcPath, testOwner)
	require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
	require.Empty(t, h.cc.Calls(), "the delete AWS accepted is polled, not sent again")
	records.Now = time.Now
	h.finish()
	require.Nil(t, h.record(vpcPath))
}

func Test_Put_NoStatusManager(t *testing.T) {
	h := newHarness(t)
	h.sm = nil
	require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	// The record keeps the request AWS accepted, so a later deploy polls it.
	require.NotEmpty(t, h.record(vpcPath).Properties.RequestToken)
}

func Test_Put_RequestTokenNotUUID(t *testing.T) {
	options := setupTest(t)
	options.AWSCloudFormationClient.EXPECT().DescribeType(gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&cloudformation.DescribeTypeOutput{Schema: aws.String(harnessSchemas[vpcType])}, nil)
	options.AWSCloudControlClient.EXPECT().CreateResource(gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&cloudcontrol.CreateResourceOutput{ProgressEvent: &cctypes.ProgressEvent{RequestToken: aws.String("not-a-uuid")}}, nil)

	request, err := http.NewRequest(http.MethodPut, vpcPath, strings.NewReader(`{"properties": {"CidrBlock": "10.0.0.0/16"}}`))
	require.NoError(t, err)
	withOwner(request)
	controller, err := newTestPutController(options.ControllerOptions(), options.Clients())
	require.NoError(t, err)
	_, err = controller.Run(rpctest.NewARMRequestContext(request), nil, request)
	require.ErrorContains(t, err, "not a UUID")
}

func Test_Put_ReadingKnownResourceFails(t *testing.T) {
	h := newHarness(t)
	h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) { rec.Properties.AWSIdentifier = "vpc-1" })
	h.cc.Errors["GetResource"] = awsError(&smithy.GenericAPIError{Code: "InternalFailure", Message: "unavailable", Fault: smithy.FaultServer})
	require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
}

func Test_Put_SchemaWithoutPrimaryIdentifier(t *testing.T) {
	h := newHarness(t)
	harnessSchemas["AWS::Test::NoIdentifier"] = `{}`
	defer delete(harnessSchemas, "AWS::Test::NoIdentifier")
	resp := h.put(providers+"AWS.Test/NoIdentifier/x", map[string]any{})
	require.Equal(t, http.StatusInternalServerError, resp.status)
	require.Contains(t, resp.raw, "primaryIdentifier")
	require.Empty(t, h.cc.Calls())
}

func Test_Put_BodyWithoutProperties(t *testing.T) {
	h := newHarness(t)
	resp := h.putBody(vpcPath, testOwner, map[string]any{})
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	require.Equal(t, `{}`, h.cc.Calls()[0].Document)
}

// Test_Reservation_RejectsCompetingRequests interleaves a second request while UCP waits on AWS for the first one. The
// record is reserved before every AWS call, so the second request gets 409 and the first one's values are kept.
func Test_Reservation_RejectsCompetingRequests(t *testing.T) {
	t.Run("a no-op PUT racing an update", func(t *testing.T) {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
		h.finish()

		var competing response
		h.cc.Before["UpdateResource"] = func() {
			competing = h.put(bktPath, map[string]any{"BucketName": "assets"})
		}
		resp := h.put(bktPath, map[string]any{"BucketName": "assets", "Tags": []any{"a"}})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Equal(t, http.StatusConflict, competing.status, competing.raw)
		require.Contains(t, competing.message(), "still running")

		h.finish()
		require.Equal(t, map[string]any{"BucketName": "assets", "Tags": []any{"a"}}, h.record(bktPath).Properties.LastApplied)

		// A later deploy that omits the tags clears them in AWS.
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)
		h.finish()
		require.Equal(t, map[string]any{"BucketName": "assets"}, h.cc.Resource(bucketType, "assets"))
	})

	t.Run("a PUT racing a delete", func(t *testing.T) {
		h := newHarness(t)
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.finish()

		var competing response
		h.cc.Before["DeleteResource"] = func() {
			competing = h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16", "EnableDnsSupport": true})
		}
		require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
		require.Equal(t, http.StatusConflict, competing.status, competing.raw)

		h.finish()
		require.Nil(t, h.record(vpcPath))
		require.Zero(t, h.cc.Count(vpcType))
	})

	t.Run("a DELETE racing a create", func(t *testing.T) {
		h := newHarness(t)
		var competing response
		h.cc.Before["CreateResource"] = func() {
			competing = h.delete(vpcPath, testOwner)
		}
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		require.Equal(t, http.StatusConflict, competing.status, competing.raw)
		h.finish()
		require.Equal(t, "id-1", h.record(vpcPath).Properties.AWSIdentifier)
	})
}

// Test_Reservation_Recovery covers a reservation that UCP saved but never followed with a tracked request, for example
// because UCP stopped while it called AWS. Once it is stale, the next request recovers it by operation.
func Test_Reservation_Recovery(t *testing.T) {
	stale := func(t *testing.T) {
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
		t.Cleanup(func() { records.Now = time.Now })
	}

	t.Run("update: the pending properties count as applied", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Put(bucketType, "assets", map[string]any{"BucketName": "assets", "Tags": []any{"a"}})
		h.saveRecord(bktPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "assets"
			rec.Properties.LastApplied = map[string]any{"BucketName": "assets"}
			rec.Properties.PendingLastApplied = map[string]any{"BucketName": "assets", "Tags": []any{"a"}}
			rec.Properties.PendingOperation = records.OperationUpdate
			rec.SetProvisioningState(v1.ProvisioningStateUpdating)
		})
		// While the reservation is fresh, a request waits.
		require.Equal(t, http.StatusConflict, h.put(bktPath, map[string]any{"BucketName": "assets"}).status)

		stale(t)
		h.cc.Calls()
		// The deploy omits the tags the interrupted update may have set, so they are cleared.
		resp := h.put(bktPath, map[string]any{"BucketName": "assets"})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Contains(t, calls[len(calls)-1].Document, `"op":"remove","path":"/Tags"`)
		records.Now = time.Now
		h.finish()
		require.Equal(t, map[string]any{"BucketName": "assets"}, h.cc.Resource(bucketType, "assets"))
	})

	t.Run("delete: the delete is sent again", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Put(vpcType, "vpc-1", map[string]any{"VpcId": "vpc-1"})
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "vpc-1"
			rec.Properties.PendingOperation = records.OperationDelete
			rec.SetProvisioningState(v1.ProvisioningStateDeleting)
		})
		stale(t)
		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		records.Now = time.Now
		h.finish()
		require.Nil(t, h.record(vpcPath))
		require.Zero(t, h.cc.Count(vpcType))
	})

	t.Run("delete: a PUT resumes it and retries", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "vpc-gone"
			rec.Properties.PendingOperation = records.OperationDelete
			rec.SetProvisioningState(v1.ProvisioningStateDeleting)
		})
		stale(t)
		resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "interrupted delete")
		require.Nil(t, h.record(vpcPath), "AWS no longer had it, so the record is removed")
	})

	t.Run("delete: AWS fails, then the error is returned", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "vpc-1"
			rec.Properties.PendingOperation = records.OperationDelete
			rec.SetProvisioningState(v1.ProvisioningStateDeleting)
		})
		h.cc.Errors["DeleteResource"] = awsError(&smithy.GenericAPIError{Code: "InternalFailure", Message: "unavailable", Fault: smithy.FaultServer})
		stale(t)
		require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{}).status)
		rec := h.record(vpcPath)
		require.Empty(t, rec.Properties.PendingOperation)
		require.False(t, records.IsRunning(rec), "the reservation is released, so the next request does not wait")
	})

	t.Run("create: the create is sent again with the client token", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.Properties.PendingOperation = records.OperationCreate
			rec.SetProvisioningState(v1.ProvisioningStateProvisioning)
		})
		stale(t)
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		calls := h.cc.Calls()
		require.Equal(t, "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111", calls[len(calls)-1].ClientToken)
	})
}

// Test_Delete_UncertainCreate covers a DELETE of a record whose first create may have reached AWS: it has a client
// token but no identifier.
func Test_Delete_UncertainCreate(t *testing.T) {
	t.Run("create accepted, request token save fails, then DELETE", func(t *testing.T) {
		h := newHarness(t)
		// The reservation saves; saving the request AWS accepted fails.
		allow := 1
		inner := h.db
		h.db = saveFailingDB{Client: inner, allow: &allow, err: errors.New("database is down")}
		require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.db = inner
		require.Equal(t, 1, h.cc.Count(vpcType))
		rec := h.record(vpcPath)
		require.Empty(t, rec.Properties.AWSIdentifier)
		require.NotEmpty(t, rec.Properties.ClientToken)

		// The reservation is still fresh, so the DELETE does not remove the record.
		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.NotNil(t, h.record(vpcPath))

		// Once it is stale, the DELETE recovers the create from AWS and deletes the VPC.
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
		t.Cleanup(func() { records.Now = time.Now })
		h.cc.Calls()
		resp = h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource", "DeleteResource"}, operations(calls))
		require.Equal(t, rec.Properties.ClientToken, calls[0].ClientToken)
		require.Equal(t, "id-1", calls[1].Identifier)
		records.Now = time.Now
		h.finish()
		require.Nil(t, h.record(vpcPath))
		require.Zero(t, h.cc.Count(vpcType))
	})

	uncertain := func(t *testing.T) *harness {
		h := newHarness(t)
		h.cc.Errors["CreateResource"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		delete(h.cc.Errors, "CreateResource")
		h.cc.Calls()
		return h
	}

	t.Run("AWS never had the create: it is created and then deleted", func(t *testing.T) {
		h := uncertain(t)
		require.Zero(t, h.cc.Count(vpcType))
		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		h.finish()
		require.Nil(t, h.record(vpcPath))
		require.Zero(t, h.cc.Count(vpcType))
	})

	t.Run("the create is still running: 409 and the create is tracked", func(t *testing.T) {
		h := uncertain(t)
		h.cc.PendingReads = 1
		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "still running in AWS")
		h.finish()
		rec := h.record(vpcPath)
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.ClientToken)

		require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
		h.finish()
		require.Zero(t, h.cc.Count(vpcType))
	})

	t.Run("the create failed in AWS: only the record is removed", func(t *testing.T) {
		h := uncertain(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		require.Equal(t, http.StatusNoContent, h.delete(vpcPath, testOwner).status)
		require.Nil(t, h.record(vpcPath))
	})

	// A rejected replay does not show that the original create failed, so the record is kept and the error returned,
	// never a 204 that leaves the resource in AWS untracked.
	t.Run("AWS throttles the resend: the record is kept", func(t *testing.T) {
		h := uncertain(t)
		token := h.record(vpcPath).Properties.ClientToken
		h.cc.Errors["CreateResource"] = throttled()
		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusTooManyRequests, resp.status, resp.raw)
		require.Contains(t, resp.message(), "Rate exceeded")
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
		rec := h.record(vpcPath)
		require.NotNil(t, rec)
		require.Equal(t, token, rec.Properties.ClientToken)
		require.False(t, records.IsRunning(rec))

		// The next DELETE recovers the create and deletes the VPC.
		delete(h.cc.Errors, "CreateResource")
		require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
		h.finish()
		require.Nil(t, h.record(vpcPath))
		require.Zero(t, h.cc.Count(vpcType))
	})

	t.Run("the create call fails: the record is kept", func(t *testing.T) {
		h := uncertain(t)
		h.cc.Errors["CreateResource"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.delete(vpcPath, testOwner).status)
		rec := h.record(vpcPath)
		require.NotEmpty(t, rec.Properties.ClientToken)
		require.False(t, records.IsRunning(rec))
	})

	t.Run("reading the create status fails: the record is kept", func(t *testing.T) {
		h := uncertain(t)
		h.cc.Errors["GetResourceRequestStatus"] = errors.New("throttled")
		require.Equal(t, http.StatusInternalServerError, h.delete(vpcPath, testOwner).status)
		rec := h.record(vpcPath)
		require.NotEmpty(t, rec.Properties.ClientToken)
		require.False(t, records.IsRunning(rec))
	})

	t.Run("a record with no client token has nothing in AWS", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {})
		require.Equal(t, http.StatusNoContent, h.delete(vpcPath, testOwner).status)
		require.Empty(t, h.cc.Calls())
	})
}

const (
	// credentialType has an identifier AWS assigns and a write-only property.
	credentialType = "AWS::Test::Credential"
	credentialPath = providers + "AWS.Test/Credential/app-credential"
)

// acceptCreate sends a first create of credentialType that AWS accepts, but whose request token UCP fails to save, and
// makes the reservation stale.
func acceptCreate(t *testing.T, h *harness, properties map[string]any) {
	allow := 1
	inner := h.db
	h.db = saveFailingDB{Client: inner, allow: &allow, err: errors.New("database is down")}
	require.Equal(t, http.StatusInternalServerError, h.put(credentialPath, properties).status)
	h.db = inner
	require.Empty(t, h.record(credentialPath).Properties.AWSIdentifier)
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	t.Cleanup(func() { records.Now = time.Now })
	h.cc.Calls()
}

// acceptedCreate returns a harness with a first create from acceptCreate that succeeds in AWS.
func acceptedCreate(t *testing.T, properties map[string]any) *harness {
	h := newHarness(t)
	acceptCreate(t, h, properties)
	require.Equal(t, 1, h.cc.Count(credentialType))
	return h
}

// Test_Delete_UncertainCreateWithWriteOnly covers a DELETE that recovers a create of a type with write-only properties.
// The resend has no write-only values, so its body differs from the original create, and AWS returns
// ClientTokenConflictException naming the original request instead of returning it.
func Test_Delete_UncertainCreateWithWriteOnly(t *testing.T) {
	accepted := func(t *testing.T) *harness {
		return acceptedCreate(t, map[string]any{"Size": "small", "Password": password})
	}
	conflict := func(message string) error {
		return &smithy.OperationError{ServiceID: "CloudControl", OperationName: "CreateResource", Err: &smithyhttp.ResponseError{Err: &cctypes.ClientTokenConflictException{Message: aws.String(message)}}}
	}

	t.Run("the conflict names the create: the resource is deleted", func(t *testing.T) {
		h := accepted(t)
		token := h.record(credentialPath).Properties.ClientToken
		resp := h.delete(credentialPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource", "DeleteResource"}, operations(calls))
		require.Equal(t, token, calls[0].ClientToken)
		require.NotContains(t, calls[0].Document, password)
		require.Equal(t, "id-1", calls[1].Identifier)
		records.Now = time.Now
		h.finish()
		require.Nil(t, h.record(credentialPath))
		require.Zero(t, h.cc.Count(credentialType))
	})

	t.Run("the create is still running: 409 and the create is tracked", func(t *testing.T) {
		h := accepted(t)
		h.cc.PendingReads = 1
		resp := h.delete(credentialPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "still running in AWS")
		records.Now = time.Now
		h.finish()
		rec := h.record(credentialPath)
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.ClientToken)

		require.Equal(t, http.StatusAccepted, h.delete(credentialPath, testOwner).status)
		h.finish()
		require.Zero(t, h.cc.Count(credentialType))
	})

	t.Run("the create failed in AWS: only the record is removed", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		acceptCreate(t, h, map[string]any{"Size": "small", "Password": password})

		require.Equal(t, http.StatusNoContent, h.delete(credentialPath, testOwner).status)
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
		require.Nil(t, h.record(credentialPath))
	})

	// Polling the request the conflict names fails, so UCP does not know the create's outcome and keeps the record.
	t.Run("reading the create status fails: the record is kept", func(t *testing.T) {
		h := accepted(t)
		token := h.record(credentialPath).Properties.ClientToken
		h.cc.Errors["GetResourceRequestStatus"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.delete(credentialPath, testOwner).status)
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
		rec := h.record(credentialPath)
		require.Equal(t, token, rec.Properties.ClientToken)
		require.Empty(t, rec.Properties.AWSIdentifier)
		require.False(t, records.IsRunning(rec))

		// The next DELETE recovers the create and deletes the resource.
		delete(h.cc.Errors, "GetResourceRequestStatus")
		require.Equal(t, http.StatusAccepted, h.delete(credentialPath, testOwner).status)
		records.Now = time.Now
		h.finish()
		require.Nil(t, h.record(credentialPath))
		require.Zero(t, h.cc.Count(credentialType))
	})

	// A conflict whose message has no request token UCP can read fails the DELETE with 400 and keeps the record,
	// because it does not show what happened to the original create.
	for name, message := range map[string]string{
		"no request token":              "ClientToken %s is already associated with an existing operation",
		"a request token for elsewhere": "ClientToken 0d6f2a1e-9a43-4f6e-8a7e-6d7b3c2a1f00 is already associated with an existing operation with RequestToken 5cebd516-0f6b-44ca-aa7d-3b687f2bf7a3",
	} {
		t.Run("the conflict has "+name+": 400 and the record is kept", func(t *testing.T) {
			h := accepted(t)
			token := h.record(credentialPath).Properties.ClientToken
			if strings.Contains(message, "%s") {
				message = fmt.Sprintf(message, token)
			}
			h.cc.Errors["CreateResource"] = conflict(message)
			resp := h.delete(credentialPath, testOwner)
			require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
			require.Equal(t, message, resp.message())
			require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
			rec := h.record(credentialPath)
			require.Equal(t, token, rec.Properties.ClientToken)
			require.Empty(t, rec.Properties.AWSIdentifier)
			require.False(t, records.IsRunning(rec))
			require.Equal(t, 1, h.cc.Count(credentialType))
		})
	}
}

// Test_EngineEdgeCases covers inputs and failures the main flows do not reach.
func Test_EngineEdgeCases(t *testing.T) {
	t.Run("a schema that is not JSON", func(t *testing.T) {
		h := newHarness(t)
		harnessSchemas["AWS::Test::BadSchema"] = `not json`
		defer delete(harnessSchemas, "AWS::Test::BadSchema")
		require.Equal(t, http.StatusInternalServerError, h.put(providers+"AWS.Test/BadSchema/x", map[string]any{}).status)
		require.Empty(t, h.cc.Calls())
	})

	t.Run("a schema without a primary identifier on a create retry", func(t *testing.T) {
		h := newHarness(t)
		harnessSchemas["AWS::Test::NoIdentifier"] = `{}`
		defer delete(harnessSchemas, "AWS::Test::NoIdentifier")
		path := providers + "AWS.Test/NoIdentifier/x"
		h.saveRecord(path, func(rec *datamodel.AWSResource) {
			rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
		resp := h.put(path, map[string]any{})
		require.Equal(t, http.StatusInternalServerError, resp.status)
		require.Contains(t, resp.raw, "primaryIdentifier")
	})

	t.Run("AWS returns properties that are not JSON", func(t *testing.T) {
		options := setupTest(t)
		saveTestRecord(t, options, vpcPath, func(rec *datamodel.AWSResource) { rec.Properties.AWSIdentifier = "vpc-1" })
		options.AWSCloudFormationClient.EXPECT().DescribeType(gomock.Any(), gomock.Any(), gomock.Any()).Return(
			&cloudformation.DescribeTypeOutput{Schema: aws.String(harnessSchemas[vpcType])}, nil).AnyTimes()
		options.AWSCloudControlClient.EXPECT().GetResource(gomock.Any(), gomock.Any(), gomock.Any()).Return(
			&cloudcontrol.GetResourceOutput{ResourceDescription: &cctypes.ResourceDescription{Identifier: aws.String("vpc-1"), Properties: aws.String("not json")}}, nil).Times(2)

		for _, run := range []struct {
			factory controllerFactory
			method  string
		}{{newTestPutController, http.MethodPut}, {NewGetAWSResource, http.MethodGet}} {
			request, err := http.NewRequest(run.method, vpcPath, strings.NewReader(`{"properties": {}}`))
			require.NoError(t, err)
			withOwner(request)
			controller, err := run.factory(options.ControllerOptions(), options.Clients())
			require.NoError(t, err)
			_, err = controller.Run(rpctest.NewARMRequestContext(request), nil, request)
			require.Error(t, err, run.method)
		}
	})

	t.Run("removing the record fails after AWS rejected a create", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Errors["CreateResource"] = awsError(&smithy.GenericAPIError{Code: "ValidationException", Message: "bad", Fault: smithy.FaultClient})
		h.failSavesAfter(1, errors.New("database is down"))
		require.Equal(t, http.StatusBadRequest, h.put(vpcPath, map[string]any{}).status)
	})

	t.Run("recovering a create with no pending values", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
		require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
		require.Equal(t, `{}`, h.cc.Calls()[0].Document)
	})

	t.Run("saving a recovered create fails", func(t *testing.T) {
		for name, pending := range map[string]int{"after it succeeded": 0, "while it runs": 1} {
			t.Run(name, func(t *testing.T) {
				h := newHarness(t)
				h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
					rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
					rec.SetProvisioningState(v1.ProvisioningStateAccepted)
				})
				h.cc.PendingReads = pending
				// The reservation saves; the next save fails.
				h.failSavesAfter(1, errors.New("database is down"))
				require.Equal(t, http.StatusInternalServerError, h.delete(vpcPath, testOwner).status)
			})
		}
	})

	t.Run("POST /:get with a body that is not JSON", func(t *testing.T) {
		h := newHarness(t)
		req, err := http.NewRequest(http.MethodPost, providers+"AWS.EC2/VPC/:get", strings.NewReader("{"))
		require.NoError(t, err)
		controller, err := NewGetAWSResourceWithPost(h.options(), h.clients(), retry.NewNoOpRetryer())
		require.NoError(t, err)
		resp, err := controller.Run(rpctest.NewARMRequestContext(req), nil, req)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		require.NoError(t, resp.Apply(t.Context(), w, req))
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}

// Test_Put_UncertainCreateWithWriteOnly covers a PUT that resumes a first create of a type with write-only properties
// when the template differs from the original create, so AWS returns ClientTokenConflictException naming the original
// request instead of returning it.
func Test_Put_UncertainCreateWithWriteOnly(t *testing.T) {
	original := map[string]any{"Size": "small", "Tier": "gold", "Password": password}

	// The resumed PUT continues as an update with the template. The original create's values count as applied, so
	// Tier, which the template no longer sets, is cleared.
	t.Run("the create succeeded: the request continues as an update", func(t *testing.T) {
		h := acceptedCreate(t, original)
		token := h.record(credentialPath).Properties.ClientToken
		resp := h.put(credentialPath, map[string]any{"Size": "large", "Password": "rotated"})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource", "GetResource", "UpdateResource"}, operations(calls))
		require.Equal(t, token, calls[0].ClientToken)
		require.Equal(t, "id-1", calls[2].Identifier)
		records.Now = time.Now
		h.finish()

		require.Equal(t, 1, h.cc.Count(credentialType))
		require.Equal(t, map[string]any{"Size": "large", "Password": "rotated"}, h.cc.Resource(credentialType, "id-1"))
		rec := h.record(credentialPath)
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.ClientToken)
		require.Equal(t, map[string]any{"Size": "large"}, rec.Properties.LastApplied)
		require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
	})

	t.Run("the create succeeded and nothing changes: 200", func(t *testing.T) {
		h := acceptedCreate(t, original)
		resp := h.put(credentialPath, map[string]any{"Size": "small", "Tier": "gold"})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"CreateResource", "GetResource"}, operations(h.cc.Calls()))
		rec := h.record(credentialPath)
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.ClientToken)
		require.Equal(t, map[string]any{"Size": "small", "Tier": "gold"}, rec.Properties.LastApplied)
		require.Nil(t, rec.Properties.PendingLastApplied)
		require.False(t, records.IsRunning(rec))
	})

	t.Run("the create is still running: 409 and the create is tracked", func(t *testing.T) {
		h := acceptedCreate(t, original)
		h.cc.PendingReads = 1
		resp := h.put(credentialPath, map[string]any{"Size": "large", "Password": password})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "still running in AWS")
		records.Now = time.Now
		h.finish()
		rec := h.record(credentialPath)
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.ClientToken)
		require.Equal(t, map[string]any{"Size": "small", "Tier": "gold"}, rec.Properties.LastApplied, "the original create's values are applied")

		require.Equal(t, http.StatusCreated, h.put(credentialPath, map[string]any{"Size": "large", "Password": password}).status)
		h.finish()
		require.Equal(t, map[string]any{"Size": "large", "Password": password}, h.cc.Resource(credentialType, "id-1"))
	})

	// Recovering a create that AWS failed answers with the fault AWS reported: 429 with Throttled when AWS limited the
	// rate of calls, which isn't the request's fault, 400 when the request caused the failure, and 500 only when AWS
	// itself failed. The record is settled as the worker settles it (see records.FailCreate): AWS assigns the
	// credential's identifier, so a create AWS rejected made nothing and its record is removed, and one that failed on
	// AWS's side may have made a credential UCP can't find, so its record stays, marked, and the next deploy fails.
	for name, tt := range map[string]struct {
		code        cctypes.HandlerErrorCode
		status      int
		armCode     string
		made        bool
		unconfirmed bool
	}{
		"a client error":          {code: cctypes.HandlerErrorCodeInvalidRequest, status: http.StatusBadRequest, armCode: v1.CodeInvalid},
		"an unauthorized tagging": {code: cctypes.HandlerErrorCodeUnauthorizedTaggingOperation, status: http.StatusBadRequest, armCode: v1.CodeInvalid},
		"throttling":              {code: cctypes.HandlerErrorCodeThrottling, status: http.StatusTooManyRequests, armCode: v1.CodeThrottled, unconfirmed: true},
		"a server error":          {code: cctypes.HandlerErrorCodeServiceInternalError, status: http.StatusInternalServerError, armCode: v1.CodeInternal, unconfirmed: true},
		"a server error after AWS made the credential": {code: cctypes.HandlerErrorCodeServiceInternalError, status: http.StatusInternalServerError, armCode: v1.CodeInternal, made: true, unconfirmed: true},
	} {
		t.Run("the create failed with "+name, func(t *testing.T) {
			h := newHarness(t)
			h.cc.FailNext, h.cc.FailNextMade, h.cc.FailNextHidesIdentifier = tt.code, tt.made, tt.made
			acceptCreate(t, h, original)
			made := 0
			if tt.made {
				made = 1
			}
			require.Equal(t, made, h.cc.Count(credentialType))

			resp := h.put(credentialPath, map[string]any{"Size": "large", "Password": password})
			require.Equal(t, tt.status, resp.status, resp.raw)
			require.Equal(t, tt.armCode, resp.code())
			require.Contains(t, resp.message(), "the request failed")
			require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
			if !tt.unconfirmed {
				require.Nil(t, h.record(credentialPath))

				// The next deploy starts over with a new client token.
				require.Equal(t, http.StatusCreated, h.put(credentialPath, map[string]any{"Size": "large", "Password": password}).status)
				records.Now = time.Now
				h.finish()
				require.Equal(t, 1, h.cc.Count(credentialType))
				return
			}
			rec := h.record(credentialPath)
			require.NotNil(t, rec.Properties.UnconfirmedCreate)
			require.Empty(t, rec.Properties.ClientToken)

			// The next deploy fails without calling AWS, and a delete clears the record without calling AWS.
			resp = h.put(credentialPath, map[string]any{"Size": "large", "Password": password})
			require.Equal(t, http.StatusConflict, resp.status, resp.raw)
			require.Contains(t, resp.message(), "AWS may have made the AWS resource")
			require.Empty(t, h.cc.Calls())
			require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, h.delete(credentialPath, testOwner).status)
			require.Empty(t, h.cc.Calls())
			require.Nil(t, h.record(credentialPath))
			require.Equal(t, made, h.cc.Count(credentialType), "AWS keeps any credential it made")
		})
	}

	t.Run("reading the create status fails: the record is kept", func(t *testing.T) {
		h := acceptedCreate(t, original)
		before := h.record(credentialPath)
		h.cc.Errors["GetResourceRequestStatus"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.put(credentialPath, map[string]any{"Size": "large", "Password": password}).status)
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
		rec := h.record(credentialPath)
		require.Equal(t, before.Properties.ClientToken, rec.Properties.ClientToken)
		require.Equal(t, before.Properties.PendingLastApplied, rec.Properties.PendingLastApplied)
		require.Empty(t, rec.Properties.AWSIdentifier)
		require.False(t, records.IsRunning(rec))

		delete(h.cc.Errors, "GetResourceRequestStatus")
		require.Equal(t, http.StatusCreated, h.put(credentialPath, map[string]any{"Size": "large", "Password": password}).status)
		records.Now = time.Now
		h.finish()
		require.Equal(t, 1, h.cc.Count(credentialType))
		require.Equal(t, "large", h.cc.Resource(credentialType, "id-1")["Size"])
	})

	t.Run("the conflict has no request token: 400 and the record is kept", func(t *testing.T) {
		h := acceptedCreate(t, original)
		token := h.record(credentialPath).Properties.ClientToken
		message := "ClientToken " + token + " is already associated with an existing operation"
		h.cc.Errors["CreateResource"] = &smithy.OperationError{ServiceID: "CloudControl", OperationName: "CreateResource", Err: &smithyhttp.ResponseError{Err: &cctypes.ClientTokenConflictException{Message: aws.String(message)}}}
		resp := h.put(credentialPath, map[string]any{"Size": "large", "Password": password})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Equal(t, message, resp.message())
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
		rec := h.record(credentialPath)
		require.Equal(t, token, rec.Properties.ClientToken)
		require.Empty(t, rec.Properties.AWSIdentifier)
		require.False(t, records.IsRunning(rec))
	})

	// The record has the identifier, so the next deploy reads the resource and updates it.
	t.Run("reading the created resource fails: the identifier is kept", func(t *testing.T) {
		h := acceptedCreate(t, original)
		h.cc.Errors["GetResource"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.put(credentialPath, map[string]any{"Size": "large", "Password": password}).status)
		rec := h.record(credentialPath)
		require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.ClientToken)
		require.False(t, records.IsRunning(rec))

		delete(h.cc.Errors, "GetResource")
		require.Equal(t, http.StatusCreated, h.put(credentialPath, map[string]any{"Size": "large", "Password": password}).status)
		records.Now = time.Now
		h.finish()
		require.Equal(t, "large", h.cc.Resource(credentialType, "id-1")["Size"])
	})

	t.Run("the created resource was deleted outside Radius: it is created again", func(t *testing.T) {
		h := acceptedCreate(t, original)
		token := h.record(credentialPath).Properties.ClientToken
		h.cc.Before["GetResource"] = func() { h.cc.Remove(credentialType, "id-1") }
		resp := h.put(credentialPath, map[string]any{"Size": "large", "Password": password})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource", "GetResource", "CreateResource"}, operations(calls))
		require.NotEqual(t, token, calls[2].ClientToken)
		records.Now = time.Now
		h.finish()
		rec := h.record(credentialPath)
		require.Equal(t, "id-2", rec.Properties.AWSIdentifier)
		require.Equal(t, map[string]any{"Size": "large", "Password": password}, h.cc.Resource(credentialType, "id-2"))
	})

	// The resume and the reservation save; the save after reading AWS fails. The failed request rotated the password,
	// so its fingerprint must not count as applied: the next deploy with that password must send it.
	for name, tt := range map[string]struct {
		setup    func(h *harness)
		recovers bool
	}{
		"saving the identifier":     {setup: func(h *harness) {}, recovers: true},
		"saving the running create": {setup: func(h *harness) { h.cc.PendingReads = 1 }, recovers: true},
		"removing the record":       {setup: func(h *harness) { h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest }},
	} {
		t.Run(name+" fails: 500", func(t *testing.T) {
			h := newHarness(t)
			tt.setup(h)
			acceptCreate(t, h, original)
			template := map[string]any{"Size": "large", "Password": "rotated"}
			inner := h.db
			allow := 2
			h.db = saveFailingDB{Client: inner, allow: &allow, err: errors.New("database is down")}
			resp := h.put(credentialPath, template)
			require.Equal(t, http.StatusInternalServerError, resp.status, resp.raw)
			require.NotEmpty(t, h.record(credentialPath).Properties.ClientToken)
			if !tt.recovers {
				return
			}

			// The next deploy finds the failed request's reservation stale.
			h.db = inner
			now := records.LastModified(h.record(credentialPath)).Add(records.StaleAfter + time.Minute)
			records.Now = func() time.Time { return now }
			require.Equal(t, http.StatusCreated, h.put(credentialPath, template).status)
			records.Now = time.Now
			h.finish()
			require.Equal(t, "rotated", h.cc.Resource(credentialType, "id-1")["Password"])
		})
	}
}

// Test_Put_UncertainCreateWithWriteOnly_Fingerprints checks that a PUT that recovers a first create after a client token
// conflict compares the template's write-only values with the fingerprints of the create AWS has.
func Test_Put_UncertainCreateWithWriteOnly_Fingerprints(t *testing.T) {
	original := map[string]any{"Size": "small", "Password": password}

	// updated recovers the create with the template, finishes the update, and returns the patch UCP sent.
	updated := func(t *testing.T, h *harness, template map[string]any) string {
		t.Helper()
		resp := h.put(credentialPath, template)
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource", "GetResource", "UpdateResource"}, operations(calls))
		records.Now = time.Now
		h.finish()
		return calls[2].Document
	}

	t.Run("an unchanged password is not sent", func(t *testing.T) {
		h := acceptedCreate(t, original)
		patch := updated(t, h, map[string]any{"Size": "large", "Password": password})
		require.Contains(t, patch, "/Size")
		require.NotContains(t, patch, "/Password")
		require.Equal(t, password, h.cc.Resource(credentialType, "id-1")["Password"])
	})

	t.Run("a changed password is sent", func(t *testing.T) {
		h := acceptedCreate(t, original)
		patch := updated(t, h, map[string]any{"Size": "large", "Password": "rotated"})
		require.Contains(t, patch, "/Password")
		require.Equal(t, "rotated", h.cc.Resource(credentialType, "id-1")["Password"])
	})

	// AWS rejects a resend with a new password, so the record must keep the fingerprints of the create AWS has, or the
	// next PUT with that password would not send it.
	t.Run("a resend AWS rejected does not replace the fingerprints", func(t *testing.T) {
		h := acceptedCreate(t, original)
		template := map[string]any{"Size": "large", "Password": "rotated"}
		h.cc.Errors["CreateResource"] = throttled()
		require.Equal(t, http.StatusTooManyRequests, h.put(credentialPath, template).status)
		delete(h.cc.Errors, "CreateResource")
		h.cc.Calls()

		patch := updated(t, h, template)
		require.Contains(t, patch, "/Password")
		require.Equal(t, "rotated", h.cc.Resource(credentialType, "id-1")["Password"])
	})

	t.Run("a resend AWS rejected keeps the fingerprints of the create", func(t *testing.T) {
		h := acceptedCreate(t, original)
		h.cc.Errors["CreateResource"] = throttled()
		require.Equal(t, http.StatusTooManyRequests, h.put(credentialPath, map[string]any{"Size": "large", "Password": "rotated"}).status)
		delete(h.cc.Errors, "CreateResource")
		h.cc.Calls()

		patch := updated(t, h, map[string]any{"Size": "large", "Password": password})
		require.NotContains(t, patch, "/Password")
	})

	// A resend with the original body gets the original request, so its fingerprints are the create's.
	t.Run("a resend AWS accepted records its fingerprints", func(t *testing.T) {
		h := acceptedCreate(t, original)
		require.Equal(t, http.StatusCreated, h.put(credentialPath, original).status)
		records.Now = time.Now
		h.finish()
		require.NotNil(t, h.record(credentialPath).Properties.Fingerprints)
		h.cc.Calls()

		require.Equal(t, http.StatusCreated, h.put(credentialPath, map[string]any{"Size": "large", "Password": password}).status)
		calls := h.cc.Calls()
		require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls))
		require.NotContains(t, calls[1].Document, "/Password")
	})

	// A resend whose outcome is unknown may be the create AWS has, or not, so UCP no longer knows which password AWS
	// has, and sends it.
	t.Run("a resend with an unknown outcome drops the fingerprints", func(t *testing.T) {
		h := acceptedCreate(t, original)
		template := map[string]any{"Size": "large", "Password": "rotated"}
		h.cc.Errors["CreateResource"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.put(credentialPath, template).status)
		require.Nil(t, h.record(credentialPath).Properties.PendingFingerprints)
		delete(h.cc.Errors, "CreateResource")
		h.cc.Calls()

		patch := updated(t, h, template)
		require.Contains(t, patch, "/Password")
		require.Equal(t, "rotated", h.cc.Resource(credentialType, "id-1")["Password"])
	})
}
