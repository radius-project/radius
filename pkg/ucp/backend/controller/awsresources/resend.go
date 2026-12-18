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

package awsresources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// maxResends is how many times the worker sends a Cloud Control call again after AWS fails it for a temporary reason
// (see ucp_aws.RequestStatus.IsTemporary), before the operation fails with AWS's last error.
const maxResends = 4

// resendDelay returns how long the worker waits before it sends a call again for the attempt-th time, counting from
// 1: ucp_aws.MinResendInterval, doubling up to ucp_aws.MaxResendInterval.
func resendDelay(attempt int) time.Duration {
	return min(ucp_aws.MinResendInterval<<(attempt-1), ucp_aws.MaxResendInterval)
}

// waitCloudControl waits for the Cloud Control request of rec's operation op, as ucp_aws.WaitForRequest does. When AWS
// fails the request for a temporary reason and the call can be sent again (see canResend), it waits resendDelay and
// sends it again with resend, up to maxResends times. When the operation's timeout, counted from when UCP queued it,
// would pass before the call is sent, it fails with AWS's error instead. The worker's context has no deadline: the
// worker ends a timed-out operation as canceled, without AWS's error. It returns a result instead when a resend ends
// the run, such as when the record can't be saved, or a delete found the resource gone.
func (c *AwaitController) waitCloudControl(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request, rec *datamodel.AWSResource, op string) (*ucp_aws.RequestStatus, *ctrl.Result, error) {
	region := id.FindScope(resources_aws.ScopeRegions)
	for {
		status, err := ucp_aws.WaitForRequest(ctx, c.clients.CloudControl, region, pollToken(rec))
		var failed *ucp_aws.RequestStatus
		if !errors.As(err, &failed) || !canResend(rec, op, failed) {
			return status, nil, err
		}
		attempt := rec.Properties.Resend.Attempts + 1
		delay := resendDelay(attempt)
		if since := rec.Properties.Resend.Since; since != nil && Now().Add(delay).After(since.Add(request.Timeout())) {
			// The operation would time out before the call is sent, so it fails now with AWS's error.
			return status, nil, err
		}
		ucplog.FromContextOrDiscard(ctx).Info("AWS failed the Cloud Control request for a temporary reason; sending it again", "alias", id.Name(), "code", failed.Code, "attempt", attempt)
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("stopped before sending the AWS Cloud Control request again: %w", ctx.Err())
		case <-time.After(delay):
		}
		next, result := c.resend(ctx, store, id, request, rec, op, attempt)
		if result != nil {
			return nil, result, nil
		}
		rec = next
	}
}

// pollToken returns the Cloud Control request the worker polls for rec's operation: the last one it sent again, or
// the operation's first.
func pollToken(rec *datamodel.AWSResource) string {
	if resend := rec.Properties.Resend; resend != nil && resend.RequestToken != "" {
		return resend.RequestToken
	}
	return rec.Properties.RequestToken
}

// canResend reports whether the worker sends op's call again after AWS failed it with failed. AWS must have failed it
// for a temporary reason, the record must hold what the call needs (see datamodel.AWSResend), and the worker must not
// have sent it maxResends times. A create that may have made the resource (see mayHaveMade) isn't sent again, and an
// update or a delete needs the identifier to send.
func canResend(rec *datamodel.AWSResource, op string, failed *ucp_aws.RequestStatus) bool {
	resend := rec.Properties.Resend
	if !failed.IsTemporary() || resend == nil || resend.Attempts >= maxResends {
		return false
	}
	switch op {
	case records.OperationCreate:
		return !mayHaveMade(rec, failed) && records.IsFirstCreate(rec)
	case records.OperationUpdate:
		return len(resend.Patch) > 0 && rec.Properties.AWSIdentifier != ""
	default:
		return rec.Properties.AWSIdentifier != ""
	}
}

// mayHaveMade reports whether a create AWS failed with failed may have made the resource: AWS assigns the resource's
// identifier, and reported one. Cloud Control reports the identifier of a create whose properties give it even when the
// create made nothing, and a create that found the identifier taken made nothing.
func mayHaveMade(rec *datamodel.AWSResource, failed *ucp_aws.RequestStatus) bool {
	return failed.Identifier != "" && rec.Properties.AWSIdentifier == "" && failed.Code != string(cctypes.HandlerErrorCodeAlreadyExists)
}

// resendToken returns the client token of the attempt-th call the worker sends again for the operation operationID.
// The same attempt always gets the same token, so when the worker can't tell whether a call it sent reached AWS, such
// as after a restart, it sends it again, and Cloud Control returns the request it has instead of making a second one.
func resendToken(operationID uuid.UUID, attempt int) string {
	return fmt.Sprintf("%s-resend-%d", operationID, attempt)
}

// resend sends the attempt-th call of op again, and returns the record that polls its request. A create first saves
// the call's client token on the record, so a request that finds the create, such as a DELETE that resumes it, sends
// the same token. When the call may have reached AWS but UCP can't tell, it requeues the operation, and the next run
// sends the same attempt again with the same token. When AWS rejected it, the operation fails with the earlier
// request's error, except for a throttle, which counts as an attempt.
func (c *AwaitController) resend(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request, rec *datamodel.AWSResource, op string, attempt int) (*datamodel.AWSResource, *ctrl.Result) {
	token := resendToken(request.OperationID, attempt)
	if op == records.OperationCreate {
		saved, err := updateFound(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) (bool, error) {
			rec.Properties.ClientToken = token
			return false, nil
		})
		if result := savedResult(ctx, id, saved, err); result != nil {
			return nil, result
		}
		rec = saved
	}

	requestToken, err := c.send(ctx, id, rec, op, token)
	if conflict, ok := ucp_aws.ConflictingRequestToken(err, token); ok {
		requestToken, err = conflict, nil
	}
	attempts := attempt
	switch {
	case err == nil:
	case op == records.OperationDelete && ucp_aws.IsAWSResourceNotFoundError(err):
		// AWS deleted the resource, such as before it failed the earlier request, so the delete is done.
		if err := update(ctx, store, id, request.OperationID, func(*datamodel.AWSResource) bool { return true }); errors.Is(err, errSuperseded) {
			r := superseded(id)
			return nil, &r
		} else if err != nil {
			r := requeue(ctx, err)
			return nil, &r
		}
		return nil, &ctrl.Result{}
	case !ucp_aws.IsClientFault(err) || awsapi.Retried(err):
		// An earlier attempt of the call may have reached AWS (see awsapi.Retried), so the next run sends it again
		// with the same token.
		r := requeue(ctx, fmt.Errorf("UCP sent the AWS Cloud Control call of %q again, but can't tell whether AWS has it: %w", id.Name(), err))
		return nil, &r
	case !ucp_aws.IsThrottled(err):
		// AWS rejected the call, so it won't succeed, and the operation fails with the earlier request's error.
		attempts = maxResends
	}
	saved, err := updateFound(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) (bool, error) {
		if rec.Properties.Resend == nil {
			rec.Properties.Resend = &datamodel.AWSResend{}
		}
		rec.Properties.Resend.Attempts = attempts
		if requestToken != "" {
			rec.Properties.Resend.RequestToken = requestToken
		}
		return false, nil
	})
	if result := savedResult(ctx, id, saved, err); result != nil {
		return nil, result
	}
	return saved, nil
}

// savedResult returns the result that ends the run after a save of the record of id returned saved and err, or nil
// when it saved.
func savedResult(ctx context.Context, id resources.ID, saved *datamodel.AWSResource, err error) *ctrl.Result {
	switch {
	case errors.Is(err, errSuperseded):
		r := superseded(id)
		return &r
	case err != nil:
		r := requeue(ctx, err)
		return &r
	case saved == nil:
		r := superseded(id)
		return &r
	}
	return nil
}

// send sends op's call to Cloud Control with the client token, and returns the request token.
func (c *AwaitController) send(ctx context.Context, id resources.ID, rec *datamodel.AWSResource, op string, token string) (string, error) {
	typeName := resources_aws.ToAWSResourceType(id)
	region := func(o *cloudcontrol.Options) { o.Region = id.FindScope(resources_aws.ScopeRegions) }
	switch op {
	case records.OperationCreate:
		desired := rec.Properties.PendingLastApplied
		if desired == nil {
			desired = map[string]any{}
		}
		state, err := json.Marshal(desired)
		if err != nil {
			return "", err
		}
		out, err := c.clients.CloudControl.CreateResource(ctx, &cloudcontrol.CreateResourceInput{
			TypeName: aws.String(typeName), DesiredState: aws.String(string(state)), ClientToken: aws.String(token),
		}, region)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.ProgressEvent.RequestToken), nil
	case records.OperationUpdate:
		patch, err := json.Marshal(rec.Properties.Resend.Patch)
		if err != nil {
			return "", err
		}
		out, err := c.clients.CloudControl.UpdateResource(ctx, &cloudcontrol.UpdateResourceInput{
			TypeName: aws.String(typeName), Identifier: aws.String(rec.Properties.AWSIdentifier),
			PatchDocument: aws.String(string(patch)), ClientToken: aws.String(token),
		}, region)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.ProgressEvent.RequestToken), nil
	default:
		out, err := c.clients.CloudControl.DeleteResource(ctx, &cloudcontrol.DeleteResourceInput{
			TypeName: aws.String(typeName), Identifier: aws.String(rec.Properties.AWSIdentifier), ClientToken: aws.String(token),
		}, region)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.ProgressEvent.RequestToken), nil
	}
}
