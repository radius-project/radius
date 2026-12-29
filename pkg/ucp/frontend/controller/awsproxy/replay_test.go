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
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/stretchr/testify/require"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
)

// Test_Replay_RabbitMQUsers deploys an Amazon MQ for RabbitMQ broker through UCP, against AWS's responses. A redeploy
// that changes only the tags updates the broker without sending Users. A redeploy that changes the user's password
// fails with 400 before UCP calls AWS, and the original deploys after it. A Cloud Control update that sends the same
// Users fails with InvalidRequest, which is why UCP never sends them after create. To record it, export
// RADIUS_REC_RUN. It creates a publicly accessible, single-instance mq.m7g.medium broker, the smallest RabbitMQ takes,
// and deletes it.
func Test_Replay_RabbitMQUsers(t *testing.T) {
	s := awsreplay.New(t, "testdata/rabbitmqusers.json")
	run := s.Input("RADIUS_REC_RUN")
	password, changed := "Rec-"+run+"-Password1", "Rec-"+run+"-Password2"
	s.Scrub(password, changed)
	cfg := s.Config(t.Context())
	h := newHarness(t)
	if s.Recording() {
		// The broker takes about 15 minutes to create, so the worker reads its request less often than in tests.
		ucp_aws.MinPollInterval, ucp_aws.MaxPollInterval = 30*time.Second, 30*time.Second
	}
	cc := cloudcontrol.NewFromConfig(cfg)
	h.aws = &ucp_aws.Clients{CloudControl: cc, CloudFormation: cloudformation.NewFromConfig(cfg)}
	path := providers + "AWS.AmazonMQ/Broker/radius-rec-" + run
	properties := func(password string, team string) map[string]any {
		return map[string]any{
			"BrokerName":              "radius-rec-" + run,
			"EngineType":              "RABBITMQ",
			"EngineVersion":           "3.13",
			"HostInstanceType":        "mq.m7g.medium",
			"DeploymentMode":          "SINGLE_INSTANCE",
			"PubliclyAccessible":      true,
			"AutoMinorVersionUpgrade": true,
			"Users":                   []any{map[string]any{"Username": "radius", "Password": password}},
			"Tags":                    []any{map[string]any{"Key": "radius-recording", "Value": run}, map[string]any{"Key": "team", "Value": team}},
		}
	}

	// A broker costs money while it runs, so a recording that fails deletes it, once AWS has assigned its identifier.
	var identifier string
	deleted := false
	if s.Recording() {
		t.Cleanup(func() {
			if deleted {
				return
			}
			if identifier == "" {
				t.Logf("delete any broker tagged radius-recording=%s in AWS: the recording failed before it read the broker's identifier", run)
				return
			}
			ctx, cancel := awsreplay.CleanupContext(t)
			defer cancel()
			out, err := cc.DeleteResource(ctx, &cloudcontrol.DeleteResourceInput{TypeName: aws.String(brokerType), Identifier: aws.String(identifier)})
			if err == nil {
				_, err = ucp_aws.WaitForRequest(ctx, cc, awsreplay.Region, aws.ToString(out.ProgressEvent.RequestToken))
			}
			if err != nil && !ucp_aws.IsAWSResourceNotFoundError(err) {
				t.Errorf("failed to delete the broker %s after the recording failed, so delete it in AWS: %v", identifier, err)
			}
		})
	}

	resp := h.put(path, properties(password, "a"))
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	requireSucceeded(t, h.finish())
	identifier = h.record(path).Properties.AWSIdentifier
	require.NotEmpty(t, identifier)

	resp = h.put(path, properties(password, "b"))
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	requireSucceeded(t, h.finish())

	resp = h.put(path, properties(changed, "b"))
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	require.Contains(t, resp.message(), "can only be set when it is created, and the template changes them: Users.")

	resp = h.put(path, properties(password, "b"))
	require.Equal(t, http.StatusOK, resp.status, resp.raw)

	// Cloud Control rejects an update that sends Users, even with the user the broker has.
	patch, err := json.Marshal([]map[string]any{{"op": "add", "path": "/Users", "value": properties(password, "b")["Users"]}})
	require.NoError(t, err)
	out, err := cc.UpdateResource(t.Context(), &cloudcontrol.UpdateResourceInput{
		TypeName: aws.String(brokerType), Identifier: aws.String(identifier), PatchDocument: aws.String(string(patch)),
	})
	require.NoError(t, err)
	_, err = ucp_aws.WaitForRequest(t.Context(), cc, awsreplay.Region, aws.ToString(out.ProgressEvent.RequestToken))
	var failed *ucp_aws.RequestStatus
	require.ErrorAs(t, err, &failed)
	require.Equal(t, "InvalidRequest", failed.Code)
	require.Contains(t, failed.Message, "Users cannot be specified")

	resp = h.delete(path, testOwner)
	require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
	requireSucceeded(t, h.finish())
	require.Nil(t, h.record(path))
	deleted = true
}

// requireSucceeded requires every operation the worker ran to have succeeded.
func requireSucceeded(t *testing.T, results []ctrl.Result) {
	t.Helper()
	require.NotEmpty(t, results)
	for _, result := range results {
		require.Nil(t, result.Error, "%+v", result.Error)
	}
}
