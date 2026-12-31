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
	"maps"
	"strings"
	"sync"
	"time"

	"uuid"

	"github.com/wI2L/jsondiff"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// sendStart sends the first call of a native operation that waits for AWS to take it, because the handler reported
// that something the resource depends on is busy (native.NotReady). It returns the record once AWS took the call, so
// Run waits for the operation as for any other, or nil and the operation's result.
//
// Until the handler's ReadyTimeout passes, counted from when this worker started, it:
//
//  1. Claims the call: it saves records.StartSending with its own holder ID, checking the ETag, only while the record
//     still shows the operation waiting. If the record no longer shows this operation, a new request replaced it, and
//     the worker stops without calling AWS. Only the worker that holds the claim sends the call and saves what came of
//     it.
//  2. Sends the call with the tokens the request saved: the client token and generated name, the update token and
//     state, or the delete token. While it sends, it renews the claim every records.ClaimRenewInterval, and it stops
//     the call once records.ClaimLease passes since the start of its last renewal that saved, or after
//     records.MaxSend.
//  3. When the handler reports NotReady again, or AWS throttled the call and took nothing, saves that it waits
//     (records.StartWaiting) and tries again later.
//
// Once AWS took the call, the record no longer waits. Any other error settles the record as a start call that failed
// at the request does (records.StartFailed). When the timeout passes, nothing reached AWS, so the operation fails and
// the record is settled as rejected. A first create AWS never had keeps a record that holds no resource, instead of
// removing it, so a redelivered operation reports the same failure (see endClaim).
//
// A worker that finds the call claimed by another worker, such as another delivery of the operation, or one that
// stopped, waits while the claim changes. Once it has seen the claim stay the same for records.StaleAfter, by its own
// clock, the sender has stopped the call by its own lease, so the operation fails with an unknown outcome, and the
// next request continues as after any interrupted call: it finds a create by the handler's Recovery, sends an update
// again with its token, and sends a delete again with its delete token. The worker never sends that call itself,
// because a call AWS may have must never go back to waiting, where a new request could replace it. A stop while
// waiting leaves the record waiting, and the redelivered operation waits again.
func (c *AwaitController) sendStart(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request, op string) (*datamodel.AWSResource, ctrl.Result, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	typeName := resources_aws.ToAWSResourceType(id)
	t := c.clients.Native.Lookup(typeName)
	region := id.FindScope(resources_aws.ScopeRegions)
	var holder string
	var timeout time.Duration
	if t != nil {
		timeout = t.Handler.Options().ReadyTimeout
	}
	deadline := Now().Add(timeout)
	interval := ucp_aws.MinPollInterval
	var watched claimMark
	var watchedSince time.Time
	for {
		var rec *datamodel.AWSResource
		var claimed *claimTaken
		var err error
		// The lease counts on this worker's own clock, so it holds while the process is stopped, and clock skew between
		// workers doesn't move it.
		var claimedAt time.Time
		switch {
		case t == nil:
			message := fmt.Sprintf("A native handler started the operation on the AWS resource %q, but UCP has no native handler for %s. Deploy again.", id.Name(), typeName)
			var result ctrl.Result
			if result, claimed = endWaiting(ctx, store, id, request, v1.ErrorDetails{Code: v1.CodeInternal, Message: message}); claimed == nil {
				return nil, result, nil
			}
		case !Now().Before(deadline):
			reason, changed := "", false
			if current, _, getErr := store.Get(ctx, id); getErr == nil && current != nil {
				reason, changed = current.Properties.StartReason, current.Properties.StartChanged
			}
			sent := "Nothing was sent to AWS."
			if changed {
				sent = "AWS has applied part of it."
			}
			message := fmt.Sprintf("UCP waited %s for AWS to take the %s of the AWS resource %q, because %s. %s Deploy again.", timeout, strings.ToLower(op), id.Name(), reason, sent)
			// Nothing failed in UCP or AWS, so the operation fails as a conflict, as the request does when it doesn't
			// wait, or as throttled when AWS kept limiting the rate of calls.
			code := v1.CodeConflict
			if reason == throttledReason {
				code = v1.CodeThrottled
			}
			var result ctrl.Result
			if result, claimed = endWaiting(ctx, store, id, request, v1.ErrorDetails{Code: code, Message: message}); claimed == nil {
				return nil, result, nil
			}
		default:
			// Each claim gets its own holder, so a worker that watched an earlier claim of this operation never takes a
			// later one for the same claim.
			holder = uuid.New().String()
			claimedAt = time.Now()
			rec, err = saveStart(ctx, store, id, request.OperationID, claimMark{state: records.StartWaiting}, func(rec *datamodel.AWSResource) {
				rec.Properties.StartState = records.StartSending
				rec.Properties.StartHolder = holder
				rec.Properties.StartRenewal = 0
				// The call may reach AWS from now on.
				records.MarkCreateSent(rec)
			})
			errors.As(err, &claimed)
		}
		switch {
		case claimed != nil && claimed.state == "":
			// Another delivery of this operation sent the call, and AWS took it, so this one only waits for it.
			return claimed.rec, ctrl.Result{}, nil
		case claimed != nil:
			// Another worker holds the claim. Releasing the operation while that worker may still send the call would
			// let a request remove the record while the call creates the resource, so this one waits until it has seen
			// the claim stay the same for StaleAfter.
			mark := markOf(claimed.rec)
			if mark != watched {
				watched, watchedSince = mark, Now()
			}
			if Now().Sub(watchedSince) >= records.StaleAfter {
				message := fmt.Sprintf("UCP stopped while it sent the %s of the AWS resource %q, so it can't tell whether AWS took it. Deploy again to continue.", strings.ToLower(op), id.Name())
				if t == nil {
					message = fmt.Sprintf("A native handler started the operation on the AWS resource %q, but UCP has no native handler for %s. Deploy again.", id.Name(), typeName)
				}
				if result, changed := endClaim(ctx, store, id, request, op, mark, native.OutcomeUnknown, "", v1.ErrorDetails{Code: v1.CodeInternal, Message: message}); !changed {
					return nil, result, nil
				}
				continue
			}
			if err := sleep(ctx, interval); err != nil {
				return nil, ctrl.Result{}, fmt.Errorf("stopped waiting for another attempt to send the %s of the AWS resource %q: %w", strings.ToLower(op), id.Name(), err)
			}
			interval = min(interval*2, ucp_aws.MaxPollInterval)
			continue
		case errors.Is(err, errSuperseded):
			return nil, supersededOrFinished(ctx, store, id, request), nil
		case err != nil:
			return nil, requeue(ctx, err), nil
		}

		logger.Info("Sending the first call of a native AWS operation", "alias", id.Name(), "operation", op)
		mine := claimMark{state: records.StartSending, holder: holder}
		var admission *ctrl.Result
		created, claim, err := sendClaimed(ctx, store, id, request.OperationID, holder, claimedAt, func(ctx context.Context) (string, error) {
			bound, result, ok := c.bind(ctx, id, rec, op)
			if !ok {
				admission = &result
				return "", errors.New("execution record does not admit the first AWS call")
			}
			// The handler honors bound, so a claim that ends here still stops the call.
			return send(bound, t, region, rec, op)
		})
		if admission != nil {
			if claim == claimLost {
				return nil, supersededOrFinished(ctx, store, id, request), nil
			}
			if admission.Requeue {
				_, err := saveStart(ctx, store, id, request.OperationID, mine, func(rec *datamodel.AWSResource) {
					rec.Properties.StartState = records.StartWaiting
					rec.Properties.StartHolder = ""
					rec.Properties.StartRenewal = 0
				})
				if errors.As(err, &claimed) || errors.Is(err, errSuperseded) {
					return nil, supersededOrFinished(ctx, store, id, request), nil
				} else if err != nil {
					return nil, requeue(ctx, err), nil
				}
				return nil, *admission, nil
			}
			if result, changed := endClaim(ctx, store, id, request, records.PendingOperation(rec), mine, native.OutcomeRejected, "", *admission.Error); !changed {
				return nil, result, nil
			}
			return nil, supersededOrFinished(ctx, store, id, request), nil
		}
		reason, waits := waitReason(err)
		switch {
		case claim == claimLost:
			// Another worker took the claim, so it settles the operation.
			return nil, supersededOrFinished(ctx, store, id, request), nil
		case err != nil && !waits && ctx.Err() != nil:
			// The worker stopped, and the call may have reached AWS. The record still shows the claim, so another
			// delivery waits for it to stop changing, and then fails the operation with an unknown outcome.
			return nil, ctrl.Result{}, fmt.Errorf("stopped sending the %s of the AWS resource %q: %w", strings.ToLower(op), id.Name(), ctx.Err())
		case err != nil && !waits && claim == claimEnded:
			message := fmt.Sprintf("UCP stopped sending the %s of the AWS resource %q, because it couldn't keep its claim on the call, so it can't tell whether AWS took it. Deploy again to continue.", strings.ToLower(op), id.Name())
			if result, changed := endClaim(ctx, store, id, request, op, mine, native.OutcomeUnknown, created, v1.ErrorDetails{Code: v1.CodeInternal, Message: message}); !changed {
				return nil, result, nil
			}
			// Another worker took the claim, so it settles the operation.
			return nil, supersededOrFinished(ctx, store, id, request), nil
		case err == nil:
			rec, err = saveStart(ctx, store, id, request.OperationID, mine, func(rec *datamodel.AWSResource) {
				records.ClearStart(rec)
				if created != "" {
					rec.Properties.AWSIdentifier = created
				}
				records.MarkCreateSent(rec)
			})
			if errors.As(err, &claimed) || errors.Is(err, errSuperseded) {
				return nil, supersededOrFinished(ctx, store, id, request), nil
			} else if err != nil {
				// AWS took the call, and the record still shows the claim, so another delivery fails the operation with
				// an unknown outcome once the claim stops changing, and the next deploy finds the operation in AWS.
				return nil, requeue(ctx, err), nil
			}
			return rec, ctrl.Result{}, nil
		case waits:
			_, err = saveStart(ctx, store, id, request.OperationID, mine, func(rec *datamodel.AWSResource) {
				// Keep what the call sends, such as an update's patch, for the next attempt.
				rec.Properties.StartState = records.StartWaiting
				rec.Properties.StartReason = reason
				// A call that changed AWS stays changed: a later attempt AWS throttled or can't take yet changed nothing,
				// but doesn't undo it.
				rec.Properties.StartChanged = rec.Properties.StartChanged || changedAWS(err)
				rec.Properties.StartHolder = ""
				rec.Properties.StartRenewal = 0
			})
			if errors.As(err, &claimed) || errors.Is(err, errSuperseded) {
				return nil, supersededOrFinished(ctx, store, id, request), nil
			} else if err != nil {
				return nil, requeue(ctx, err), nil
			}
		case op == records.OperationDelete && isGone(err):
			// Nothing of the type is left to delete, as when the request finds so.
			if err := update(ctx, store, id, request.OperationID, func(*datamodel.AWSResource) bool { return true }); errors.Is(err, errSuperseded) {
				return nil, superseded(id), nil
			} else if err != nil {
				return nil, requeue(ctx, err), nil
			}
			return nil, ctrl.Result{}, nil
		default:
			err = awsapi.StartError(err)
			if result, changed := endClaim(ctx, store, id, request, op, mine, records.OutcomeOf(err), created, startError(err)); !changed {
				return nil, result, nil
			}
			return nil, supersededOrFinished(ctx, store, id, request), nil
		}

		if err := sleep(ctx, interval); err != nil {
			return nil, ctrl.Result{}, fmt.Errorf("stopped waiting to send the %s of the AWS resource %q: %w", strings.ToLower(op), id.Name(), err)
		}
		interval = min(interval*2, ucp_aws.MaxPollInterval)
	}
}

// claimEnd is how a worker's claim ended while it sent a call.
type claimEnd int

const (
	// claimHeld means the worker held the claim until the call returned.
	claimHeld claimEnd = iota
	// claimLost means another worker took the claim, so the call was stopped.
	claimLost
	// claimEnded means the worker's lease ran out, or the call ran for records.MaxSend, so the call was stopped.
	claimEnded
)

// sendClaimed runs call while this worker holds the claim holder, which it started to save at claimedAt. It renews
// the claim every records.ClaimRenewInterval, and stops call, by ending the context call gets, once
// records.ClaimLease passes since the start of its last renewal that saved, such as while the data store is down or
// the process is stopped, once records.MaxSend passes, or once another worker took the claim. A runtime timer ends the
// lease, so a late renewal can't keep a call going. A failed renewal is tried again at the next interval.
func sendClaimed(ctx context.Context, store *records.Store, id resources.ID, operationID uuid.UUID, holder string, claimedAt time.Time, call func(ctx context.Context) (string, error)) (string, claimEnd, error) {
	sendCtx, stop := context.WithTimeout(ctx, records.MaxSend)
	defer stop()
	var mu sync.Mutex
	end := claimHeld
	finish := func(why claimEnd) bool {
		mu.Lock()
		defer mu.Unlock()
		if end != claimHeld {
			return false
		}
		end = why
		stop()
		return true
	}
	lease := time.AfterFunc(records.ClaimLease-time.Since(claimedAt), func() { finish(claimEnded) })
	defer lease.Stop()

	renewing := make(chan struct{})
	go func() {
		defer close(renewing)
		ticker := time.NewTicker(records.ClaimRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sendCtx.Done():
				return
			case <-ticker.C:
			}
			started := time.Now()
			_, err := saveStart(sendCtx, store, id, operationID, claimMark{state: records.StartSending, holder: holder}, func(rec *datamodel.AWSResource) {
				rec.Properties.StartRenewal++
			})
			var claimed *claimTaken
			switch {
			case errors.As(err, &claimed) || errors.Is(err, errSuperseded):
				finish(claimLost)
				return
			case err == nil:
				mu.Lock()
				if end == claimHeld {
					lease.Reset(records.ClaimLease - time.Since(started))
				}
				mu.Unlock()
			}
		}
	}()
	created, err := call(sendCtx)
	if sendCtx.Err() != nil && ctx.Err() == nil {
		// The call ran for MaxSend.
		finish(claimEnded)
	}
	stop()
	<-renewing
	mu.Lock()
	defer mu.Unlock()
	return created, end, err
}

// claimMark is what a worker checks on the record before it changes the start state: the state, and for a claimed
// call, the worker that holds it. exact also checks the renewal count, for a worker that waits for another one's claim
// to stop changing.
type claimMark struct {
	state   string
	holder  string
	renewal int
	exact   bool
}

// markOf returns the claim mark the record shows, with its renewal count.
func markOf(rec *datamodel.AWSResource) claimMark {
	return claimMark{state: rec.Properties.StartState, holder: rec.Properties.StartHolder, renewal: rec.Properties.StartRenewal, exact: true}
}

// matches reports whether the record shows the claim m. A mark with no holder, such as a waiting one, only checks the
// state.
func (m claimMark) matches(rec *datamodel.AWSResource) bool {
	return rec.Properties.StartState == m.state &&
		(m.holder == "" || rec.Properties.StartHolder == m.holder) &&
		(!m.exact || rec.Properties.StartRenewal == m.renewal)
}

// sleep waits for interval, or returns ctx's error when ctx ends first.
func sleep(ctx context.Context, interval time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(interval):
		return nil
	}
}

// supersededOrFinished returns the result of an operation whose record no longer shows it: the result saved on the
// record when another delivery of the operation already finished it, and otherwise canceled, because a newer
// operation replaced it.
func supersededOrFinished(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request) ctrl.Result {
	rec, _, err := store.Get(ctx, id)
	if err == nil && rec != nil && sameRequest(rec.Properties.LastRequestToken, request.OperationID) {
		return finishedResult(rec)
	}
	return superseded(id)
}

// send makes the first call of op with what the record saved for it. A deferred call carries no write-only value, so
// a create sends the pending properties, with the generated name, and an update gets the pending properties as
// Desired.
func send(ctx context.Context, t *native.Type, region string, rec *datamodel.AWSResource, op string) (string, error) {
	switch op {
	case records.OperationCreate:
		properties, err := t.WithName(maps.Clone(rec.Properties.PendingLastApplied), rec.Properties.ClientToken)
		if err != nil {
			return "", err
		}
		if properties == nil {
			properties = map[string]any{}
		}
		return t.Handler.Create(ctx, native.CreateRequest{Region: region, Properties: properties, ClientToken: rec.Properties.ClientToken})
	case records.OperationUpdate:
		// The request saved the patch from a jsondiff.Patch, so it always converts back.
		patch := jsondiff.Patch{}
		b, _ := json.Marshal(rec.Properties.StartPatch)
		_ = json.Unmarshal(b, &patch)
		return "", t.Handler.Update(ctx, native.UpdateRequest{
			Region: region, Identifier: rec.Properties.AWSIdentifier,
			Current: rec.Properties.StartCurrent, Desired: rec.Properties.PendingLastApplied, Patch: patch,
			Token: rec.Properties.UpdateToken, State: rec.Properties.UpdateState,
		})
	default:
		return "", t.StartDelete(ctx, region, rec.Properties.AWSIdentifier, nil, rec.Properties.DeleteToken)
	}
}

// saveStart applies change to the record of the operation operationID and saves it, checking the ETag, and returns
// the record as saved. Only a record that shows the claim mark from changes, so only the worker that holds the claim
// sends the call and saves what came of it. It returns a *claimTaken when the record shows another claim, and
// errSuperseded when the record no longer shows the operation, including when a new request removed it, even after
// an attempt that lost the race to it.
func saveStart(ctx context.Context, store *records.Store, id resources.ID, operationID uuid.UUID, from claimMark, change func(rec *datamodel.AWSResource)) (*datamodel.AWSResource, error) {
	saved, err := updateFound(ctx, store, id, operationID, func(rec *datamodel.AWSResource) (bool, error) {
		// A save that lost a race runs this again on the record as it is now. A record that shows another claim isn't
		// saved, so a worker that waits for another one's claim doesn't race its renewals.
		if !from.matches(rec) {
			return false, &claimTaken{state: rec.Properties.StartState, rec: rec}
		}
		change(rec)
		return false, nil
	})
	switch {
	case err != nil:
		return nil, err
	case saved == nil:
		return nil, errSuperseded
	}
	return saved, nil
}

// claimTaken means the start state of the record isn't the one a delivery expected, because another delivery of the
// operation changed it: state is the start state the record has, and rec is the record.
type claimTaken struct {
	state string
	rec   *datamodel.AWSResource
}

func (c *claimTaken) Error() string {
	return fmt.Sprintf("another delivery of the operation changed its start state to %q", c.state)
}

// endClaim fails the operation op, whose call AWS may have, with failure, while the record still shows the claim mark.
// It settles the record by outcome, as when the call fails at the request (records.StartFailed). When AWS has nothing
// of the operation's resource, a delete AWS fully applied removes the record, and a first create AWS never had keeps a
// record that holds no resource (records.DropCreate), so a redelivered operation reports failure again. created is the
// identifier a failed create returned. It reports changed, and changes nothing, when the record shows another claim,
// such as one its holder renewed.
func endClaim(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request, op string, mark claimMark, outcome native.Outcome, created string, failure v1.ErrorDetails) (ctrl.Result, bool) {
	failure.Target = request.ResourceID
	_, err := updateFound(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) (bool, error) {
		if !mark.matches(rec) {
			return false, &claimTaken{state: rec.Properties.StartState, rec: rec}
		}
		if records.StartFailed(rec, op, outcome, created, false) {
			if op == records.OperationDelete {
				return true, nil
			}
			records.DropCreate(rec)
		}
		records.FailStart(rec, &failure)
		return false, nil
	})
	var claimed *claimTaken
	switch {
	case errors.As(err, &claimed):
		return ctrl.Result{}, true
	case errors.Is(err, errSuperseded):
		return superseded(id), false
	case err != nil:
		return requeue(ctx, err), false
	}
	return ctrl.NewFailedResult(failure), false
}

// startError returns the error details of a first call AWS refused: throttled when AWS limited the rate of calls, which
// isn't the request's fault, invalid for a client failure, such as an invalid property value, as at the request, and
// internal otherwise.
func startError(err error) v1.ErrorDetails {
	code := v1.CodeInternal
	var failure *native.Failure
	isFailure := errors.As(err, &failure)
	switch {
	case isFailure && failure.Throttled, !isFailure && ucp_aws.IsThrottled(err):
		code = v1.CodeThrottled
	case isFailure && failure.ClientError, ucp_aws.IsClientFault(err):
		code = v1.CodeInvalid
	}
	return v1.ErrorDetails{Code: code, Message: err.Error()}
}

// endWaiting fails the operation, which waits and sent nothing to AWS, with failure, and settles the record as if AWS
// rejected the call (records.DropWaiting): a first create keeps a record that holds no resource (see endClaim). It
// changes the record only while it still shows the operation waiting. Otherwise it returns a *claimTaken, because
// another delivery of the operation sends the call, or AWS took it, and the caller decides.
func endWaiting(ctx context.Context, store *records.Store, id resources.ID, request *ctrl.Request, failure v1.ErrorDetails) (ctrl.Result, *claimTaken) {
	failure.Target = request.ResourceID
	_, err := saveStart(ctx, store, id, request.OperationID, claimMark{state: records.StartWaiting}, func(rec *datamodel.AWSResource) {
		if records.DropWaiting(rec) {
			records.DropCreate(rec)
		}
		records.FailStart(rec, &failure)
	})
	var claimed *claimTaken
	switch {
	case errors.As(err, &claimed):
		return ctrl.Result{}, claimed
	case errors.Is(err, errSuperseded):
		return supersededOrFinished(ctx, store, id, request), nil
	case err != nil:
		return requeue(ctx, err), nil
	}
	return ctrl.NewFailedResult(failure), nil
}

// isGone reports whether err means a delete has nothing of its type to delete: AWS has no such resource, or the
// identifier now names a resource of another product.
func isGone(err error) bool {
	var other *native.OtherProductError
	return errors.Is(err, native.ErrNotFound) || errors.As(err, &other)
}

// changedAWS reports whether err is a native.NotReady whose operation already changed AWS (native.NotReady.Changed).
func changedAWS(err error) bool {
	var notReady *native.NotReady
	return errors.As(err, &notReady) && notReady.Changed
}

// throttledReason is why the worker waits to send a start call again that AWS throttled.
const throttledReason = "AWS limited the rate of calls"

// waitReason returns why the worker waits and sends a start call again after it failed with err, and true, when AWS
// took nothing of it: the handler reported NotReady, or AWS limited the rate of calls and rejected the call. Otherwise
// it returns false.
func waitReason(err error) (string, bool) {
	var notReady *native.NotReady
	if errors.As(err, &notReady) {
		return notReady.Reason, true
	}
	var failure *native.Failure
	if err != nil && errors.As(awsapi.StartError(err), &failure) && failure.Throttled && failure.Outcome == native.OutcomeRejected {
		return throttledReason, true
	}
	return "", false
}
