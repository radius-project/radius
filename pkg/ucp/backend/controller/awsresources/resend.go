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
	"strings"
	"time"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/wI2L/jsondiff"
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
// sends it again with resend, up to maxResends times. When a create it sent again finds its identifier taken, an
// earlier call made the resource, so it updates that resource to the template's values instead (see madeByEarlierCall).
// When the operation's timeout, counted from when UCP queued it, would pass before the call is sent, it fails with
// AWS's error instead. The worker's context has no deadline: the worker ends a timed-out operation as canceled, without
// AWS's error. It returns a result instead when a resend ends the run, such as when the record can't be saved, or a
// delete found the resource gone.
func (c *AwaitController) waitCloudControl(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request, rec *datamodel.AWSResource, op string) (*ucp_aws.RequestStatus, *ctrl.Result, error) {
	region := id.FindScope(resources_aws.ScopeRegions)
	for {
		status, err := ucp_aws.WaitForRequest(ctx, c.clients.CloudControl, region, pollToken(rec))
		var failed *ucp_aws.RequestStatus
		if !errors.As(err, &failed) {
			return status, nil, err
		}
		converge := madeByEarlierCall(rec, op, failed)
		if !converge && !canResend(rec, op, failed) {
			return status, nil, err
		}
		attempt := rec.Properties.Resend.Attempts + 1
		delay := resendDelay(attempt)
		if converge {
			// Nothing failed, so there is nothing to wait for.
			delay = 0
		}
		if since := rec.Properties.Resend.Since; since != nil && Now().Add(delay).After(since.Add(request.Timeout())) {
			// The operation would time out before the call is sent, so it fails now with AWS's error.
			return status, nil, err
		}
		ucplog.FromContextOrDiscard(ctx).Info("Sending the AWS Cloud Control call again", "alias", id.Name(), "code", failed.Code, "attempt", attempt, "converge", converge)
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("stopped before sending the AWS Cloud Control request again: %w", ctx.Err())
		case <-time.After(delay):
		}
		next, done, result := c.resend(ctx, store, id, request, op, attempt, converge)
		if result != nil {
			return nil, result, nil
		}
		if done {
			// AWS already has the template's values, so the operation succeeded without another call.
			return &ucp_aws.RequestStatus{Done: true, Succeeded: true, Identifier: next.Properties.AWSIdentifier}, nil, nil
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
// for a temporary reason, the record must say the call can be sent again (see datamodel.AWSResend), and the worker
// must not have sent it maxResends times. Each call is one a second copy can't harm:
//
//   - A delete: deleting twice deletes once, and a resource AWS already deleted ends the delete.
//   - A create whose template gives the identifier: if an earlier call made the resource, AWS refuses a second one with
//     that identifier (see madeByEarlierCall). A create whose identifier AWS assigns isn't sent again, because a failed
//     one may have made a resource without reporting it, and another call would make a second one.
//   - An update: the worker computes the patch again from a fresh read of the resource, so it sends only what AWS
//     doesn't have yet, never the patch it sent before, which may add an item to a list twice.
//
// The frontend doesn't mark a create or an update of a type with a native handler that Cloud Control serves, because
// its patch depends on the handler's schema and rules.
func canResend(rec *datamodel.AWSResource, op string, failed *ucp_aws.RequestStatus) bool {
	resend := rec.Properties.Resend
	if !failed.IsTemporary() || resend == nil || resend.Attempts >= maxResends || rec.Properties.AWSIdentifier == "" {
		return false
	}
	return op != records.OperationCreate || records.IsFirstCreate(rec)
}

// madeByEarlierCall reports whether a create AWS failed with failed found that an earlier call of the same operation
// made the resource: the worker sent the create again, and AWS refused it because a resource with the template's
// identifier exists. Before the operation, the frontend found none, so the worker updates that resource to the
// template's values instead. The budget of maxResends calls applies.
func madeByEarlierCall(rec *datamodel.AWSResource, op string, failed *ucp_aws.RequestStatus) bool {
	resend := rec.Properties.Resend
	return op == records.OperationCreate && failed.Code == string(cctypes.HandlerErrorCodeAlreadyExists) &&
		resend != nil && resend.Attempts > 0 && resend.Attempts < maxResends && rec.Properties.AWSIdentifier != "" && records.IsFirstCreate(rec)
}

// mayHaveMade reports whether a create AWS failed with failed may have made the resource: AWS assigns the resource's
// identifier, and reported one. Cloud Control reports the identifier of a create whose properties give it even when the
// create made nothing, and a create that found the identifier taken made nothing.
func mayHaveMade(rec *datamodel.AWSResource, failed *ucp_aws.RequestStatus) bool {
	return failed.Identifier != "" && rec.Properties.AWSIdentifier == "" && failed.Code != string(cctypes.HandlerErrorCodeAlreadyExists)
}

// unconfirmedCreate reports whether a first create AWS failed with failed may have made a resource UCP can't find: AWS
// assigns its identifier, reported none, and failed the request for a reason on its side, or one UCP can't classify,
// such as NetworkFailure or InternalFailure. A request AWS rejected, such as for an invalid property or a missing
// permission (see ucp_aws.RequestStatus.IsClientError), made nothing.
func unconfirmedCreate(rec *datamodel.AWSResource, failed *ucp_aws.RequestStatus) bool {
	return rec.Properties.AWSIdentifier == "" && failed.Identifier == "" && !failed.IsClientError()
}

// resentCreate reports whether the worker sent the create of the operation operationID again, so AWS may have made
// the resource under the template's identifier: the record holds the client token of a call the worker sent again.
func resentCreate(rec *datamodel.AWSResource, operationID uuid.UUID) bool {
	return rec.Properties.AWSIdentifier != "" && strings.HasPrefix(rec.Properties.ClientToken, operationID.String()+resendSuffix)
}

// resendSuffix separates the operation ID from the attempt in the client token of a call the worker sends again.
const resendSuffix = "-resend-"

// resendToken returns the client token of the attempt-th call the worker sends again for the operation operationID.
// The same attempt always gets the same token, so when the worker can't tell whether a call it sent reached AWS, such
// as after a restart, it sends it again, and Cloud Control returns the request it has instead of making a second one.
func resendToken(operationID uuid.UUID, attempt int) string {
	return fmt.Sprintf("%s%s%d", operationID, resendSuffix, attempt)
}

// notSent is an error the worker found before it sent a call again, such as a create-only property the template
// removed. Nothing reached AWS, and sending it later won't help, so the operation fails with the earlier error.
type notSent struct{ error }

// resend sends the attempt-th call of op again, and returns the record that polls its request, or true when AWS
// already has what the operation applies. When converge is true, it updates the resource an earlier create made
// instead of creating it (see madeByEarlierCall). A create first saves the call's client token on the record, so a
// request that finds the create, such as a DELETE that resumes it, sends the same token. When the call may have
// reached AWS but UCP can't tell, it requeues the operation, and the next run sends the same attempt again with the
// same token. When AWS rejected it, the operation fails with the earlier request's error, except for a throttle,
// which counts as an attempt.
func (c *AwaitController) resend(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request, op string, attempt int, converge bool) (*datamodel.AWSResource, bool, *ctrl.Result) {
	token := resendToken(request.OperationID, attempt)
	// Read the record again, so a call is sent only while this operation still owns it, and from its latest values.
	var saved *datamodel.AWSResource
	var err error
	if op == records.OperationCreate && !converge {
		saved, err = updateFound(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) (bool, error) {
			rec.Properties.ClientToken = token
			return false, nil
		})
	} else {
		saved, err = ownedRecord(ctx, store, id, request.OperationID)
	}
	if result := savedResult(ctx, id, saved, err); result != nil {
		return nil, false, result
	}
	rec := saved

	requestToken, done, err := c.send(ctx, id, rec, op, token, converge)
	if done {
		return rec, true, nil
	}
	if conflict, ok := ucp_aws.ConflictingRequestToken(err, token); ok {
		requestToken, err = conflict, nil
	}
	attempts := attempt
	var local notSent
	switch {
	case err == nil:
	case op == records.OperationDelete && ucp_aws.IsAWSResourceNotFoundError(err):
		// AWS deleted the resource, such as before it failed the earlier request, so the delete is done.
		if err := update(ctx, store, id, request.OperationID, func(*datamodel.AWSResource) bool { return true }); errors.Is(err, errSuperseded) {
			r := superseded(id)
			return nil, false, &r
		} else if err != nil {
			r := requeue(ctx, err)
			return nil, false, &r
		}
		return nil, false, &ctrl.Result{}
	case errors.As(err, &local):
		ucplog.FromContextOrDiscard(ctx).Info("Not sending the AWS Cloud Control call again", "alias", id.Name(), "reason", err.Error())
		attempts = maxResends
	case !ucp_aws.IsClientFault(err) || awsapi.Retried(err):
		// An earlier attempt of the call may have reached AWS (see awsapi.Retried), so the next run sends it again
		// with the same token.
		r := requeue(ctx, fmt.Errorf("UCP sent the AWS Cloud Control call of %q again, but can't tell whether AWS has it: %w", id.Name(), err))
		return nil, false, &r
	case !ucp_aws.IsThrottled(err):
		// AWS rejected the call, so it won't succeed, and the operation fails with the earlier request's error.
		attempts = maxResends
	}
	saved, err = updateFound(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) (bool, error) {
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
		return nil, false, result
	}
	return saved, false, nil
}

// ownedRecord reads the record of id, and returns it while the operation operationID owns it, errSuperseded when a
// newer request replaced the operation, and nil when the record is gone.
func ownedRecord(ctx context.Context, store *records.Store, id resources.ID, operationID uuid.UUID) (*datamodel.AWSResource, error) {
	rec, _, err := store.Get(ctx, id)
	switch {
	case err != nil || rec == nil:
		return nil, err
	case !sameRequest(rec.Properties.RequestToken, operationID):
		return nil, errSuperseded
	}
	return rec, nil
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

// send sends op's call to Cloud Control with the client token, and returns the request token, or true when an update
// has nothing to send. An update, and a create that converges (see madeByEarlierCall), read the resource and compute
// the patch from what AWS has now (see updatePatch).
func (c *AwaitController) send(ctx context.Context, id resources.ID, rec *datamodel.AWSResource, op string, token string, converge bool) (string, bool, error) {
	typeName := resources_aws.ToAWSResourceType(id)
	region := func(o *cloudcontrol.Options) { o.Region = id.FindScope(resources_aws.ScopeRegions) }
	switch {
	case op == records.OperationCreate && !converge:
		desired := rec.Properties.PendingLastApplied
		if desired == nil {
			desired = map[string]any{}
		}
		state, err := json.Marshal(desired)
		if err != nil {
			return "", false, notSent{err}
		}
		out, err := c.clients.CloudControl.CreateResource(ctx, &cloudcontrol.CreateResourceInput{
			TypeName: aws.String(typeName), DesiredState: aws.String(string(state)), ClientToken: aws.String(token),
		}, region)
		if err != nil {
			return "", false, err
		}
		return aws.ToString(out.ProgressEvent.RequestToken), false, nil
	case op == records.OperationDelete:
		out, err := c.clients.CloudControl.DeleteResource(ctx, &cloudcontrol.DeleteResourceInput{
			TypeName: aws.String(typeName), Identifier: aws.String(rec.Properties.AWSIdentifier), ClientToken: aws.String(token),
		}, region)
		if err != nil {
			return "", false, err
		}
		return aws.ToString(out.ProgressEvent.RequestToken), false, nil
	default:
		patch, err := c.updatePatch(ctx, id, rec)
		if err != nil {
			return "", false, err
		}
		if len(patch) == 0 {
			return "", true, nil
		}
		document, err := json.Marshal(patch)
		if err != nil {
			return "", false, notSent{err}
		}
		out, err := c.clients.CloudControl.UpdateResource(ctx, &cloudcontrol.UpdateResourceInput{
			TypeName: aws.String(typeName), Identifier: aws.String(rec.Properties.AWSIdentifier),
			PatchDocument: aws.String(string(document)), ClientToken: aws.String(token),
		}, region)
		if err != nil {
			return "", false, err
		}
		return aws.ToString(out.ProgressEvent.RequestToken), false, nil
	}
}

// updatePatch reads the resource of rec, and returns the patch that updates it to the operation's values, as the
// frontend computes it for a deploy (see records.UpdatePatch). The record holds the operation's values without
// write-only and secret values, and the frontend marks an update that changes one as not to be sent again, so the
// patch carries none.
func (c *AwaitController) updatePatch(ctx context.Context, id resources.ID, rec *datamodel.AWSResource) (jsondiff.Patch, error) {
	typeName := resources_aws.ToAWSResourceType(id)
	region := id.FindScope(resources_aws.ScopeRegions)
	desired := rec.Properties.PendingLastApplied
	if desired == nil {
		return nil, notSent{errors.New("the record has no values to apply")}
	}
	if c.clients.Native.Lookup(typeName) != nil {
		// A deploy computes the patch of a type with a native handler with the handler's schema and rules.
		return nil, notSent{errors.New("a native handler defines how the type's patch is computed")}
	}
	current, err := c.clients.CloudControl.GetResource(ctx, &cloudcontrol.GetResourceInput{
		TypeName: aws.String(typeName), Identifier: aws.String(rec.Properties.AWSIdentifier),
	}, func(o *cloudcontrol.Options) { o.Region = region })
	if err != nil {
		if ucp_aws.IsAWSResourceNotFoundError(err) {
			return nil, notSent{fmt.Errorf("AWS no longer has the resource: %w", err)}
		}
		return nil, err
	}
	info, err := c.clients.CloudFormation.DescribeType(ctx, &cloudformation.DescribeTypeInput{
		Type: cftypes.RegistryTypeResource, TypeName: aws.String(typeName),
	}, func(o *cloudformation.Options) { o.Region = region })
	if err != nil {
		return nil, err
	}
	state := []byte(aws.ToString(current.ResourceDescription.Properties))
	patch, createOnly, err := records.UpdatePatch(rec, state, desired, []byte(aws.ToString(info.Schema)), nil, false)
	if len(createOnly) > 0 {
		return nil, notSent{fmt.Errorf("the patch would remove the create-only properties %s", strings.Join(createOnly, ", "))}
	}
	if err != nil {
		return nil, notSent{err}
	}
	return patch, nil
}
