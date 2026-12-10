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

package ucp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"uuid"

	awsgo "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/retry"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/awsproxy"
	test "github.com/radius-project/radius/test/ucp"
	"github.com/radius-project/radius/test/validation"
	backoff "github.com/sethvargo/go-retry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	logGroupResourceType    = "AWS.Logs/LogGroup"
	awsLogGroupResourceType = "AWS::Logs::LogGroup"
)

func Test_AWS_GetResourceWithImageID(t *testing.T) {
	myTest := test.NewUCPTest(t, t.Name(), func(t *testing.T, url string, roundTripper http.RoundTripper) {
		ctx := t.Context()
		cfg, err := awsconfig.LoadDefaultConfig(ctx)
		require.NoError(t, err)
		pages := ec2.NewDescribeImagesPaginator(ec2.NewFromConfig(cfg), &ec2.DescribeImagesInput{
			Owners: []string{"amazon"},
			Filters: []ec2types.Filter{
				{Name: awsgo.String("name"), Values: []string{"al2023-ami-2023.*-x86_64"}},
				{Name: awsgo.String("architecture"), Values: []string{"x86_64"}},
				{Name: awsgo.String("state"), Values: []string{"available"}},
				{Name: awsgo.String("is-public"), Values: []string{"true"}},
			},
		})
		var newest ec2types.Image
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			require.NoError(t, err)
			for _, image := range page.Images {
				if awsgo.ToString(image.CreationDate) > awsgo.ToString(newest.CreationDate) {
					newest = image
				}
			}
		}
		imageID := awsgo.ToString(newest.ImageId)
		require.NotEmpty(t, imageID, "Amazon Linux 2023 must have a public AMI in %s", cfg.Region)

		body := postGetAWSResource(t, ctx, url, roundTripper, "AWS.EC2/Image", map[string]any{"ImageId": imageID})
		properties, ok := body["properties"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, imageID, properties["ImageId"])
		require.Equal(t, properties["Arn"], body["name"])
		require.NotEmpty(t, properties["Arn"])
		require.Contains(t, body["name"], "::image/"+imageID)
		require.Equal(t, "AWS.EC2/Image", body["type"])
	})
	myTest.RequiredFeatures = []test.RequiredFeature{test.FeatureAWS}
	myTest.Test(t)
}

func postGetAWSResource(t *testing.T, ctx context.Context, url string, roundTripper http.RoundTripper, resourceType string, properties map[string]any) map[string]any {
	t.Helper()
	collection, err := validation.GetResourceIdentifier(ctx, resourceType, "")
	require.NoError(t, err)
	payload, err := json.Marshal(map[string]any{"properties": properties})
	require.NoError(t, err)
	response := roundTripThrottled(t, roundTripper, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			fmt.Sprintf("%s%s:get?api-version=%s", url, collection, v20231001preview.Version), bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	defer response.Body.Close()
	requireResponseStatus(t, response, http.StatusOK)
	var body map[string]any
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	require.Equal(t, strings.TrimSuffix(collection, "/")+"/"+fmt.Sprint(body["name"]), body["id"])
	return body
}

// Test_AWS_DeployAndDeleteByAlias deploys a log group by its alias, redeploys it unchanged, and deletes it by its
// alias. UCP keeps a record of the log group under the alias, so the redeploy and the delete find it.
func Test_AWS_DeployAndDeleteByAlias(t *testing.T) {
	ctx := t.Context()

	myTest := test.NewUCPTest(t, "Test_AWS_DeployAndDeleteByAlias", func(t *testing.T, url string, roundTripper http.RoundTripper) {
		logGroupName := generateLogGroupName(t)
		cleanupTestAWSResource(t, logGroupName)
		resourceID, err := validation.GetResourceIdentifier(ctx, logGroupResourceType, logGroupName)
		require.NoError(t, err)
		resourceURL := fmt.Sprintf("%s%s?api-version=%s", url, resourceID, v20231001preview.Version)
		body, err := json.Marshal(map[string]any{"properties": map[string]any{"LogGroupName": logGroupName}})
		require.NoError(t, err)

		// The first deploy creates the log group.
		response := sendAWSRequest(t, roundTripper, http.MethodPut, resourceURL, body)
		requireResponseStatus(t, response, http.StatusCreated)
		require.NoError(t, response.Body.Close())
		waitForUCPOperation(t, roundTripper, response.Header.Get("Azure-AsyncOperation"))

		// An unchanged redeploy finds the record and changes nothing.
		response = sendAWSRequest(t, roundTripper, http.MethodPut, resourceURL, body)
		requireResponseStatus(t, response, http.StatusOK)
		require.NoError(t, response.Body.Close())

		// The delete finds the log group through the record.
		response = sendAWSRequest(t, roundTripper, http.MethodDelete, resourceURL, nil)
		requireResponseStatus(t, response, http.StatusAccepted)
		require.NoError(t, response.Body.Close())
		waitForUCPOperation(t, roundTripper, response.Header.Get("Azure-AsyncOperation"))

		response = sendAWSRequest(t, roundTripper, http.MethodGet, resourceURL, nil)
		requireResponseStatus(t, response, http.StatusNotFound)
		require.NoError(t, response.Body.Close())
	})

	myTest.RequiredFeatures = []test.RequiredFeature{test.FeatureAWS}
	myTest.Test(t)
}

// sendAWSRequest sends a request to UCP's AWS plane with the owner header that PUT and DELETE require.
func sendAWSRequest(t *testing.T, roundTripper http.RoundTripper, method string, url string, body []byte) *http.Response {
	t.Helper()
	return roundTripThrottled(t, roundTripper, func(ctx context.Context) (*http.Request, error) {
		request, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		request.Header.Set(sdkclients.AWSResourceOwnerHeader, "deploy;/planes/radius/local/resourceGroups/ucp-functional-test;;")
		return request, nil
	})
}

// throttleBackoff waits 2s, then twice as long each time, with 20% jitter. The cap is applied after the jitter, so no
// wait is longer than 20s.
func throttleBackoff() backoff.Backoff {
	return backoff.WithCappedDuration(20*time.Second, backoff.WithJitterPercent(20, backoff.NewExponential(2*time.Second)))
}

// throttleRetryer waits between attempts of a request UCP answered with 429. Tests shorten it.
var throttleRetryer = retry.NewRetryer(&retry.RetryConfig{
	BackoffStrategy: throttleBackoff(),
	MaxDuration:     2 * time.Minute,
})

// roundTripThrottled sends the request newRequest builds and sends it again while the answer is 429. UCP answers 429
// when AWS limited the rate of calls, which happens in CI because parallel runs share one AWS account. A deployment
// gets the same retry from the deployment engine, but these tests call UCP directly. newRequest builds a new request,
// with a new body, for each attempt. Any other answer is returned for the test to check, and so is the last 429 when
// the retries run out.
func roundTripThrottled(t *testing.T, roundTripper http.RoundTripper, newRequest func(ctx context.Context) (*http.Request, error)) *http.Response {
	t.Helper()
	var response *http.Response
	err := throttleRetryer.RetryFunc(t.Context(), func(ctx context.Context) error {
		response = nil
		request, err := newRequest(ctx)
		if err != nil {
			return err
		}
		answer, err := roundTripper.RoundTrip(request)
		if err != nil {
			return err
		}
		response = answer
		if answer.StatusCode != http.StatusTooManyRequests {
			return nil
		}

		// Keep the body readable, so the test can show it when this is the last attempt.
		body, err := io.ReadAll(answer.Body)
		_ = answer.Body.Close()
		answer.Body = io.NopCloser(bytes.NewReader(body))
		if err != nil {
			return err
		}
		t.Logf("UCP answered %s %s with 429: %s", request.Method, request.URL, body)
		return retry.RetryableError(fmt.Errorf("UCP answered %s %s with 429", request.Method, request.URL))
	})
	if response != nil && response.StatusCode == http.StatusTooManyRequests {
		return response
	}
	require.NoError(t, err)
	return response
}

func Test_AWS_ListResources(t *testing.T) {
	ctx := t.Context()

	myTest := test.NewUCPTest(t, "Test_AWS_ListResources", func(t *testing.T, url string, roundTripper http.RoundTripper) {
		var logGroupName = generateLogGroupName(t)
		setupTestAWSResource(t, ctx, logGroupName)
		resourceID, err := validation.GetResourceIdentifier(ctx, logGroupResourceType, logGroupName)
		require.NoError(t, err)

		// Construct resource collection url
		resourceIDParts := strings.Split(resourceID, "/")
		resourceIDParts = resourceIDParts[:len(resourceIDParts)-1]
		resourceID = strings.Join(resourceIDParts, "/")
		listURL := fmt.Sprintf("%s%s?api-version=%s", url, resourceID, v20231001preview.Version)

		// Issue the List Request
		listResponse := roundTripThrottled(t, roundTripper, func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		})

		requireResponseStatus(t, listResponse, http.StatusOK)

		defer listResponse.Body.Close()
		payload, err := io.ReadAll(listResponse.Body)
		require.NoError(t, err)
		body := map[string][]any{}
		err = json.Unmarshal(payload, &body)
		require.NoError(t, err)

		// Verify payload has at least one resource
		require.Len(t, body, 1)
		require.GreaterOrEqual(t, len(body["value"]), 1)
	})

	myTest.RequiredFeatures = []test.RequiredFeature{test.FeatureAWS}
	myTest.Test(t)
}

// Test_AWS_UnsupportedTypes checks the 400 errors UCP returns for AWS types it cannot manage. Neither request creates
// anything in AWS: UCP rejects the legacy type before it calls AWS, and rejects the read-only type after reading its
// provisioning type with CloudFormation DescribeType.
func Test_AWS_UnsupportedTypes(t *testing.T) {
	ctx := t.Context()

	myTest := test.NewUCPTest(t, "Test_AWS_UnsupportedTypes", func(t *testing.T, url string, roundTripper http.RoundTripper) {
		tests := []struct {
			name         string
			resourceType string
			properties   map[string]any
			want         string
		}{
			{
				name:         "legacy type",
				resourceType: "AWS.IAM/Policy",
				properties:   map[string]any{"PolicyName": "radius-functional-test"},
				want:         "Radius does not support the legacy AWS resource type AWS::IAM::Policy. Use AWS::IAM::ManagedPolicy, or AWS::IAM::RolePolicy, AWS::IAM::UserPolicy, or AWS::IAM::GroupPolicy for an inline policy instead.",
			},
			{
				name:         "read-only type",
				resourceType: "AWS.EC2/Image",
				properties:   map[string]any{"Name": "radius-functional-test"},
				want:         "The AWS resource type AWS::EC2::Image is created by AWS, so Radius cannot create or change it. Reference an existing resource with the Bicep `existing` keyword instead.",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				resourceID, err := validation.GetResourceIdentifier(ctx, tt.resourceType, "unused")
				require.NoError(t, err)
				collectionID := strings.TrimSuffix(resourceID, "/unused")
				putURL := fmt.Sprintf("%s%s/radius-functional-test?api-version=%s", url, collectionID, v20231001preview.Version)

				body, err := json.Marshal(map[string]any{"properties": tt.properties})
				require.NoError(t, err)
				response := sendAWSRequest(t, roundTripper, http.MethodPut, putURL, body)
				requireResponseStatus(t, response, http.StatusBadRequest)
				defer response.Body.Close()

				errorResponse := v1.ErrorResponse{}
				require.NoError(t, json.NewDecoder(response.Body).Decode(&errorResponse))
				require.NotNil(t, errorResponse.Error)
				require.Equal(t, tt.want, errorResponse.Error.Message)
			})
		}
	})

	myTest.RequiredFeatures = []test.RequiredFeature{test.FeatureAWS}
	myTest.Test(t)
}

func setupTestAWSResource(t *testing.T, ctx context.Context, resourceName string) {
	// Test setup - Create AWS resource using AWS APIs
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	require.NoError(t, err)
	var awsClient aws.AWSCloudControlClient = cloudcontrol.NewFromConfig(cfg)
	desiredState := map[string]any{
		"LogGroupName": resourceName,
	}
	desiredStateBytes, err := json.Marshal(desiredState)
	require.NoError(t, err)

	cloudControlOpts := []func(*cloudcontrol.Options){awsproxy.CloudControlRegionOption("us-west-2")}

	response, err := awsClient.CreateResource(ctx, &cloudcontrol.CreateResourceInput{
		TypeName:     &awsLogGroupResourceType,
		DesiredState: awsgo.String(string(desiredStateBytes)),
	}, cloudControlOpts...)
	require.NoError(t, err)
	waitForSuccess(t, ctx, awsClient, response.ProgressEvent.RequestToken)

	cleanupTestAWSResource(t, resourceName)
	// End of test setup
}

// cleanupTestAWSResource deletes the log group when the test ends, if it still exists.
func cleanupTestAWSResource(t *testing.T, resourceName string) {
	t.Cleanup(func() {
		// Use a fresh context because t.Context() is cancelled before cleanup runs.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute) //nolint:usetesting
		defer cancel()

		cfg, err := awsconfig.LoadDefaultConfig(cleanupCtx)
		require.NoError(t, err)
		var awsClient aws.AWSCloudControlClient = cloudcontrol.NewFromConfig(cfg)
		cloudControlOpts := []func(*cloudcontrol.Options){awsproxy.CloudControlRegionOption("us-west-2")}

		// Check if resource exists before issuing a delete because the AWS SDK async delete operation
		// seems to fail if the resource does not exist
		_, err = awsClient.GetResource(cleanupCtx, &cloudcontrol.GetResourceInput{
			Identifier: &resourceName,
			TypeName:   &awsLogGroupResourceType,
		}, cloudControlOpts...)
		if aws.IsAWSResourceNotFoundError(err) {
			return
		}
		// Just in case delete fails
		deleteOutput, err := awsClient.DeleteResource(cleanupCtx, &cloudcontrol.DeleteResourceInput{
			Identifier: &resourceName,
			TypeName:   &awsLogGroupResourceType,
		}, cloudControlOpts...)
		require.NoError(t, err)

		// Ignoring status of delete since AWS command fails if the resource does not already exist
		waitForSuccess(t, cleanupCtx, awsClient, deleteOutput.ProgressEvent.RequestToken)
	})
}

func waitForSuccess(t *testing.T, ctx context.Context, awsClient aws.AWSCloudControlClient, requestToken *string) {
	// Wait till the create is complete
	maxWaitTime := 300 * time.Second
	waiter := cloudcontrol.NewResourceRequestSuccessWaiter(awsClient)
	err := waiter.Wait(ctx, &cloudcontrol.GetResourceRequestStatusInput{
		RequestToken: requestToken,
	}, maxWaitTime)
	require.NoError(t, err)
}

func generateLogGroupName(t *testing.T) string {
	t.Helper()
	return "ucpfunctionaltest-" + uuid.New().String()
}

func requireResponseStatus(t *testing.T, response *http.Response, expectedStatus int) {
	t.Helper()
	require.NotNil(t, response)

	if response.StatusCode == expectedStatus {
		return
	}

	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	response.Body = io.NopCloser(bytes.NewReader(body))

	headerKeys := make([]string, 0, len(response.Header))
	for key := range response.Header {
		headerKeys = append(headerKeys, key)
	}
	sort.Strings(headerKeys)

	headers := make([]string, 0, len(headerKeys))
	for _, key := range headerKeys {
		headers = append(headers, fmt.Sprintf("%s=%s", key, strings.Join(response.Header.Values(key), ",")))
	}

	require.Failf(t, "unexpected response status",
		"expected status %d, got %d\nheaders: %s\nbody: %s",
		expectedStatus,
		response.StatusCode,
		strings.Join(headers, "; "),
		string(body),
	)
}

// Test_roundTripThrottled runs without a cluster or AWS.
func Test_throttleBackoff(t *testing.T) {
	next := throttleBackoff()
	for attempt := uint64(1); attempt <= 200; attempt++ {
		wait, stop := next(attempt)
		require.False(t, stop)
		require.LessOrEqual(t, wait, 20*time.Second, "attempt %d", attempt)
		require.Positive(t, wait, "attempt %d", attempt)
	}
}

func Test_roundTripThrottled(t *testing.T) {
	tests := []struct {
		name       string
		statuses   []int
		wantStatus int
		wantCalls  int
	}{
		{name: "retries 429 until UCP answers", statuses: []int{429, 429, 201}, wantStatus: 201, wantCalls: 3},
		{name: "returns another error at once", statuses: []int{500, 201}, wantStatus: 500, wantCalls: 1},
		{name: "returns the last 429 when retries run out", statuses: []int{429, 429, 429, 429, 201}, wantStatus: 429, wantCalls: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := throttleRetryer
			throttleRetryer = retry.NewRetryer(&retry.RetryConfig{BackoffStrategy: backoff.WithMaxRetries(3, backoff.NewConstant(time.Millisecond))})
			t.Cleanup(func() { throttleRetryer = original })

			var bodies, owners []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				bodies = append(bodies, string(body))
				owners = append(owners, r.Header.Get(sdkclients.AWSResourceOwnerHeader))
				w.WriteHeader(tt.statuses[len(bodies)-1])
				_, _ = fmt.Fprintf(w, `{"attempt":%d}`, len(bodies))
			}))
			t.Cleanup(server.Close)

			response := sendAWSRequest(t, http.DefaultTransport, http.MethodPut, server.URL, []byte(`{"properties":{}}`))
			defer response.Body.Close()

			require.Equal(t, tt.wantStatus, response.StatusCode)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"attempt":%d}`, tt.wantCalls), string(body))
			require.Len(t, bodies, tt.wantCalls)
			for i := range bodies {
				require.Equal(t, `{"properties":{}}`, bodies[i])
				require.NotEmpty(t, owners[i])
			}
		})
	}
}
