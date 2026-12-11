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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"go.uber.org/mock/gomock"

	armrpc_v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/stretchr/testify/require"
)

func Test_ListAWSResources(t *testing.T) {

	firstTestResource := CreateKinesisStreamTestResource(uuid.New().String())
	secondTestResource := CreateKinesisStreamTestResource(uuid.New().String())

	firstTestResourceResponseBody := map[string]any{
		"RetentionPeriodHours": 178,
		"ShardCount":           3,
	}
	firstTestResourceResponseBodyBytes, err := json.Marshal(firstTestResourceResponseBody)
	require.NoError(t, err)

	secondTestResourceResponseBody := map[string]any{
		"RetentionPeriodHours": 180,
		"ShardCount":           2,
	}
	secondTestResourceResponseBodyBytes, err := json.Marshal(secondTestResourceResponseBody)
	require.NoError(t, err)

	testOptions := setupTest(t)
	testOptions.AWSCloudControlClient.EXPECT().ListResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&cloudcontrol.ListResourcesOutput{
			ResourceDescriptions: []types.ResourceDescription{
				{
					Identifier: aws.String(firstTestResource.ResourceName),
					Properties: aws.String(string(firstTestResourceResponseBodyBytes)),
				},
				{
					Identifier: aws.String(secondTestResource.ResourceName),
					Properties: aws.String(string(secondTestResourceResponseBodyBytes)),
				},
			},
		}, nil)

	awsClients := ucp_aws.Clients{
		CloudControl:   testOptions.AWSCloudControlClient,
		CloudFormation: testOptions.AWSCloudFormationClient,
	}
	awsController, err := NewListAWSResources(testOptions.ControllerOptions(), awsClients)
	require.NoError(t, err)

	request, err := http.NewRequest(http.MethodGet, firstTestResource.CollectionPath, nil)
	require.NoError(t, err)

	ctx := rpctest.NewARMRequestContext(request)
	actualResponse, err := awsController.Run(ctx, nil, request)
	require.NoError(t, err)

	expectedResponse := armrpc_rest.NewOKResponse(map[string]any{
		"value": []any{
			map[string]any{
				"id":   firstTestResource.SingleResourcePath,
				"name": aws.String(firstTestResource.ResourceName),
				"type": firstTestResource.ResourceType,
				"properties": map[string]any{
					"RetentionPeriodHours": float64(178),
					"ShardCount":           float64(3),
				},
			},
			map[string]any{
				"id":   secondTestResource.SingleResourcePath,
				"name": aws.String(secondTestResource.ResourceName),
				"type": secondTestResource.ResourceType,
				"properties": map[string]any{
					"RetentionPeriodHours": float64(180),
					"ShardCount":           float64(2),
				},
			},
		},
	})

	require.Equal(t, expectedResponse, actualResponse)
}

func Test_ListAWSResources_Diagnostics(t *testing.T) {
	const privateMessage = "resource properties and credentials must not appear in diagnostics"
	apiErr := &smithy.GenericAPIError{
		Code: "InvalidRequestException", Message: privateMessage, Fault: smithy.FaultClient,
	}
	responseErr := &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Authorization": {"private-header"}},
		}},
		Err: apiErr,
	}
	badRequest := armrpc_rest.NewBadRequestARMResponse(armrpc_v1.ErrorResponse{
		Error: &armrpc_v1.ErrorDetails{Code: apiErr.Code, Message: privateMessage},
	})
	transportErr := errors.New(privateMessage)

	for _, tt := range []struct {
		name        string
		err         error
		want        armrpc_rest.Response
		wantError   error
		wantStatus  bool
		wantRequest bool
	}{
		{
			name: "wrapped SDK client fault",
			err: fmt.Errorf("wrapped: %w", &smithy.OperationError{
				ServiceID: "CloudControl", OperationName: "ListResources",
				Err: &awshttp.ResponseError{ResponseError: responseErr, RequestID: "aws-request-id"},
			}),
			want: badRequest, wantStatus: true, wantRequest: true,
		},
		{
			name: "response without AWS request ID",
			err: &smithy.OperationError{
				ServiceID: "CloudControl", OperationName: "ListResources", Err: responseErr,
			},
			want: badRequest, wantStatus: true,
		},
		{name: "transport error without response", err: transportErr, wantError: transportErr},
		{name: "success", want: armrpc_rest.NewOKResponse(map[string]any{"value": []any{}})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testResource := CreateKinesisStreamTestResource(uuid.New().String())
			opts := setupTest(t)
			opts.AWSCloudControlClient.EXPECT().ListResources(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(&cloudcontrol.ListResourcesOutput{}, tt.err)
			controller, err := NewListAWSResources(opts.ControllerOptions(), opts.Clients())
			require.NoError(t, err)
			request, err := http.NewRequest(http.MethodGet, testResource.CollectionPath, nil)
			require.NoError(t, err)
			var entries []string
			logger := funcr.NewJSON(func(entry string) { entries = append(entries, entry) }, funcr.Options{}).
				WithValues("correlationId", "ucp-request-id")
			ctx := logr.NewContext(rpctest.NewARMRequestContext(request), logger)

			response, err := controller.Run(ctx, nil, request)
			require.ErrorIs(t, err, tt.wantError)
			require.Equal(t, tt.want, response)
			if tt.err == nil {
				require.Empty(t, entries)
				return
			}
			require.Len(t, entries, 1)
			var entry map[string]any
			require.NoError(t, json.Unmarshal([]byte(entries[0]), &entry))
			require.Equal(t, "AWS Cloud Control list failed", entry["msg"])
			require.Equal(t, "CloudControl", entry["awsService"])
			require.Equal(t, "ListResources", entry["awsOperation"])
			require.Equal(t, AWSKinesisStreamAWSResourceType, entry["awsResourceType"])
			require.Equal(t, "us-west-2", entry["awsRegion"])
			require.Equal(t, "ucp-request-id", entry["correlationId"])
			if tt.wantStatus {
				require.Equal(t, apiErr.Code, entry["awsErrorCode"])
				require.Equal(t, float64(http.StatusBadRequest), entry["awsHTTPStatusCode"])
			} else {
				require.NotContains(t, entry, "awsErrorCode")
				require.NotContains(t, entry, "awsHTTPStatusCode")
			}
			if tt.wantRequest {
				require.Equal(t, "aws-request-id", entry["awsRequestID"])
			} else {
				require.NotContains(t, entry, "awsRequestID")
			}
			require.NotContains(t, entries[0], privateMessage)
			require.NotContains(t, entries[0], "private-header")
		})
	}
}

func Test_ListAWSResourcesEmpty(t *testing.T) {
	testResource := CreateKinesisStreamTestResource(uuid.New().String())

	testOptions := setupTest(t)
	testOptions.AWSCloudControlClient.EXPECT().ListResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(&cloudcontrol.ListResourcesOutput{}, nil)

	awsClients := ucp_aws.Clients{
		CloudControl:   testOptions.AWSCloudControlClient,
		CloudFormation: testOptions.AWSCloudFormationClient,
	}
	awsController, err := NewListAWSResources(testOptions.ControllerOptions(), awsClients)
	require.NoError(t, err)

	request, err := http.NewRequest(http.MethodGet, testResource.CollectionPath, nil)
	require.NoError(t, err)

	ctx := rpctest.NewARMRequestContext(request)
	actualResponse, err := awsController.Run(ctx, nil, request)
	require.NoError(t, err)

	expectedResponse := armrpc_rest.NewOKResponse(map[string]any{
		"value": []any{},
	})

	require.Equal(t, expectedResponse, actualResponse)
}

func Test_ListAWSResource_UnknownError(t *testing.T) {
	testResource := CreateKinesisStreamTestResource(uuid.New().String())

	testOptions := setupTest(t)
	testOptions.AWSCloudControlClient.EXPECT().ListResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("something bad happened"))

	awsClients := ucp_aws.Clients{
		CloudControl:   testOptions.AWSCloudControlClient,
		CloudFormation: testOptions.AWSCloudFormationClient,
	}
	awsController, err := NewListAWSResources(testOptions.ControllerOptions(), awsClients)
	require.NoError(t, err)

	request, err := http.NewRequest(http.MethodGet, testResource.CollectionPath, nil)
	require.NoError(t, err)

	ctx := rpctest.NewARMRequestContext(request)
	actualResponse, err := awsController.Run(ctx, nil, request)
	require.Error(t, err)

	require.Nil(t, actualResponse)
	require.Equal(t, "something bad happened", err.Error())
}

func Test_ListAWSResource_SmithyError(t *testing.T) {
	testResource := CreateKinesisStreamTestResource(uuid.New().String())

	testOptions := setupTest(t)
	testOptions.AWSCloudControlClient.EXPECT().ListResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, &smithy.OperationError{
		Err: &smithyhttp.ResponseError{
			Err: &smithy.GenericAPIError{
				Code:    "NotFound",
				Message: "Resource not found",
			},
		},
	})

	awsClients := ucp_aws.Clients{
		CloudControl:   testOptions.AWSCloudControlClient,
		CloudFormation: testOptions.AWSCloudFormationClient,
	}
	awsController, err := NewListAWSResources(testOptions.ControllerOptions(), awsClients)
	require.NoError(t, err)

	request, err := http.NewRequest(http.MethodGet, testResource.CollectionPath, nil)
	require.NoError(t, err)

	ctx := rpctest.NewARMRequestContext(request)
	actualResponse, err := awsController.Run(ctx, nil, request)
	require.NoError(t, err)

	expectedResponse := armrpc_rest.NewInternalServerErrorARMResponse(armrpc_v1.ErrorResponse{
		Error: &armrpc_v1.ErrorDetails{
			Code:    "NotFound",
			Message: "Resource not found",
		},
	})

	require.Equal(t, expectedResponse, actualResponse)
}
