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
	"errors"
	"testing"
	"time"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

// failedCreate accepts a create AWS fails with code, whose call the worker can send again: its properties give the
// identifier.
func (f *fixture) failedCreate(code cctypes.HandlerErrorCode) {
	f.t.Helper()
	f.named = true
	f.cc.FailNext = code
	f.accept(records.OperationCreate)
	since := time.Now()
	f.saveWith(func(rec *datamodel.AWSResource) { rec.Properties.Resend = &datamodel.AWSResend{Since: &since} })
}

// Test_Resend_UnknownOutcome checks a create the worker sends again whose answer it doesn't get, such as when the
// connection drops or the SDK retried the call. The run requeues, and the next one sends the same attempt with the
// same client token, so Cloud Control returns the request it has, and AWS makes one resource.
func Test_Resend_UnknownOutcome(t *testing.T) {
	for name, err := range map[string]error{
		"a lost response": errors.New("connection reset by peer"),
		"a retried call":  &retry.MaxAttemptsError{Attempt: 2, Err: &smithy.GenericAPIError{Code: "ValidationException", Fault: smithy.FaultClient}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.failedCreate(cctypes.HandlerErrorCodeNetworkFailure)
			f.cc.LostResponses = map[string]error{"CreateResource": err}
			f.cc.Calls()

			result := f.run(v1.OperationPut)
			require.True(t, result.Requeue)
			rec := f.record()
			require.Equal(t, resendToken(f.op, 1), rec.Properties.ClientToken, "a request that finds the create sends the token of the call sent again")
			require.Equal(t, 0, rec.Properties.Resend.Attempts)

			result = f.run(v1.OperationPut)
			require.Nil(t, result.Error)
			require.False(t, result.Requeue)
			calls := f.cc.Calls()
			tokens := []string{}
			for _, c := range calls {
				if c.Operation == "CreateResource" {
					tokens = append(tokens, c.ClientToken)
				}
			}
			require.Equal(t, []string{resendToken(f.op, 1), resendToken(f.op, 1)}, tokens)
			require.Len(t, f.cc.List(vpcType), 1, "one VPC")
			require.Equal(t, f.cc.List(vpcType)[0], f.record().Properties.AWSIdentifier)
		})
	}
}

// Test_Resend_Restart checks that a worker that restarts after it sent a call again polls that call's request, and
// doesn't send it again.
func Test_Resend_Restart(t *testing.T) {
	f := newFixture(t)
	f.failedCreate(cctypes.HandlerErrorCodeServiceInternalError)
	out, err := f.cc.CreateResource(t.Context(), &cloudcontrol.CreateResourceInput{TypeName: aws.String(vpcType), DesiredState: aws.String(`{"CidrBlock":"10.0.0.0/16"}`), ClientToken: aws.String(resendToken(f.op, 1))})
	require.NoError(t, err)
	f.saveWith(func(rec *datamodel.AWSResource) {
		rec.Properties.ClientToken = resendToken(f.op, 1)
		rec.Properties.Resend = &datamodel.AWSResend{Attempts: 1, RequestToken: aws.ToString(out.ProgressEvent.RequestToken)}
	})
	f.cc.Calls()

	result := f.run(v1.OperationPut)
	require.Nil(t, result.Error)
	for _, c := range f.cc.Calls() {
		require.NotEqual(t, "CreateResource", c.Operation, "the restarted worker polls the request it sent")
	}
	rec := f.record()
	require.NotEmpty(t, rec.Properties.AWSIdentifier)
	require.Nil(t, rec.Properties.Resend)
}

func Test_CanResend(t *testing.T) {
	temporary := &ucp_aws.RequestStatus{Code: string(cctypes.HandlerErrorCodeNetworkFailure)}
	record := func(change func(p *datamodel.AWSResourceProperties)) *datamodel.AWSResource {
		rec := &datamodel.AWSResource{}
		rec.Properties.Resend = &datamodel.AWSResend{}
		rec.Properties.ClientToken = "token"
		rec.Properties.AWSIdentifier = "id-1"
		change(&rec.Properties)
		return rec
	}
	none := func(*datamodel.AWSResourceProperties) {}
	assigned := func(p *datamodel.AWSResourceProperties) { p.AWSIdentifier = "" }
	for _, tt := range []struct {
		name   string
		rec    *datamodel.AWSResource
		op     string
		failed *ucp_aws.RequestStatus
		want   bool
	}{
		{"a create whose properties give the identifier", record(none), records.OperationCreate, temporary, true},
		{"a create whose properties give the identifier, which AWS reported", record(none), records.OperationCreate, &ucp_aws.RequestStatus{Code: temporary.Code, Identifier: "id-1"}, true},
		{"a create whose identifier AWS assigns", record(assigned), records.OperationCreate, temporary, false},
		{"a create whose identifier AWS assigns, which AWS reported", record(assigned), records.OperationCreate, &ucp_aws.RequestStatus{Code: temporary.Code, Identifier: "id-1"}, false},
		{"update", record(none), records.OperationUpdate, temporary, true},
		{"delete", record(none), records.OperationDelete, temporary, true},
		{"a failure that isn't temporary", record(none), records.OperationCreate, &ucp_aws.RequestStatus{Code: "NotStabilized"}, false},
		{"a call that carries a write-only value", record(func(p *datamodel.AWSResourceProperties) { p.Resend = nil }), records.OperationUpdate, temporary, false},
		{"sent too many times", record(func(p *datamodel.AWSResourceProperties) { p.Resend.Attempts = maxResends }), records.OperationDelete, temporary, false},
		{"a create that finished", record(func(p *datamodel.AWSResourceProperties) { p.ClientToken = "" }), records.OperationCreate, temporary, false},
		{"an update without an identifier", record(assigned), records.OperationUpdate, temporary, false},
		{"a delete without an identifier", record(assigned), records.OperationDelete, temporary, false},
	} {
		require.Equal(t, tt.want, canResend(tt.rec, tt.op, tt.failed), tt.name)
	}
}

func Test_MadeByEarlierCall(t *testing.T) {
	exists := &ucp_aws.RequestStatus{Code: string(cctypes.HandlerErrorCodeAlreadyExists)}
	record := func(change func(p *datamodel.AWSResourceProperties)) *datamodel.AWSResource {
		rec := &datamodel.AWSResource{}
		rec.Properties.Resend = &datamodel.AWSResend{Attempts: 1}
		rec.Properties.ClientToken = "token"
		rec.Properties.AWSIdentifier = "app-bucket"
		change(&rec.Properties)
		return rec
	}
	none := func(*datamodel.AWSResourceProperties) {}
	for _, tt := range []struct {
		name   string
		rec    *datamodel.AWSResource
		op     string
		failed *ucp_aws.RequestStatus
		want   bool
	}{
		{"a create sent again finds its identifier taken", record(none), records.OperationCreate, exists, true},
		{"the first call finds the identifier taken", record(func(p *datamodel.AWSResourceProperties) { p.Resend.Attempts = 0 }), records.OperationCreate, exists, false},
		{"another failure", record(none), records.OperationCreate, &ucp_aws.RequestStatus{Code: "InvalidRequest"}, false},
		{"no calls left", record(func(p *datamodel.AWSResourceProperties) { p.Resend.Attempts = maxResends }), records.OperationCreate, exists, false},
		{"an update", record(none), records.OperationUpdate, exists, false},
		{"a create that isn't sent again", record(func(p *datamodel.AWSResourceProperties) { p.Resend = nil }), records.OperationCreate, exists, false},
	} {
		require.Equal(t, tt.want, madeByEarlierCall(tt.rec, tt.op, tt.failed), tt.name)
	}
}

func Test_ResendDelay(t *testing.T) {
	ucp_aws.MinResendInterval, ucp_aws.MaxResendInterval = 30*time.Second, 5*time.Minute
	t.Cleanup(func() { ucp_aws.MinResendInterval, ucp_aws.MaxResendInterval = time.Millisecond, time.Millisecond })
	require.Equal(t, []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute},
		[]time.Duration{resendDelay(1), resendDelay(2), resendDelay(3), resendDelay(4), resendDelay(5)})
}

// Test_Resend_TimeoutCutsShort checks that when the operation's timeout, counted from when UCP queued it, would pass
// before the worker sends a call again, the operation fails now with AWS's error, instead of the worker waiting until
// it times out. The run's context has no deadline, as the worker's doesn't.
func Test_Resend_TimeoutCutsShort(t *testing.T) {
	f := newFixture(t)
	f.failedCreate(cctypes.HandlerErrorCodeNetworkFailure)
	ucp_aws.MinResendInterval, ucp_aws.MaxResendInterval = time.Hour, time.Hour
	t.Cleanup(func() { ucp_aws.MinResendInterval, ucp_aws.MaxResendInterval = time.Millisecond, time.Millisecond })
	f.cc.Calls()

	start := time.Now()
	result := f.run(v1.OperationPut)
	require.Less(t, time.Since(start), 10*time.Second)
	require.Equal(t, v1.CodeInternal, result.Error.Code)
	require.Contains(t, result.Error.Message, "NetworkFailure")
	for _, c := range f.cc.Calls() {
		require.NotEqual(t, "CreateResource", c.Operation)
	}
	require.Nil(t, f.record(), "the create made nothing")
}

// Test_Resend_AWSAssignedCreate checks a create whose identifier AWS assigns, which AWS fails for a temporary reason
// after it made the resource without reporting its identifier: the worker doesn't send it again, so AWS has one VPC.
func Test_Resend_AWSAssignedCreate(t *testing.T) {
	f := newFixture(t)
	f.cc.FailNext, f.cc.FailNextMade, f.cc.FailNextHidesIdentifier = cctypes.HandlerErrorCodeNetworkFailure, true, true
	f.accept(records.OperationCreate)
	since := time.Now()
	f.saveWith(func(rec *datamodel.AWSResource) { rec.Properties.Resend = &datamodel.AWSResend{Since: &since} })
	f.cc.Calls()

	result := f.run(v1.OperationPut)
	require.Equal(t, v1.CodeInternal, result.Error.Code)
	require.Contains(t, result.Error.Message, "NetworkFailure")
	for _, c := range f.cc.Calls() {
		require.NotEqual(t, "CreateResource", c.Operation)
	}
	require.Len(t, f.cc.List(vpcType), 1, "one VPC")
}

// Test_Resend_RecordFromOlderUCP checks an operation an older UCP's frontend queued, whose record doesn't say how to
// send the call again: it fails on a temporary failure, as before, and its record is marked, since AWS may have made
// the VPC.
func Test_Resend_RecordFromOlderUCP(t *testing.T) {
	f := newFixture(t)
	f.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
	f.accept(records.OperationCreate)
	f.cc.Calls()
	result := f.run(v1.OperationPut)
	require.Equal(t, v1.CodeInternal, result.Error.Code)
	for _, c := range f.cc.Calls() {
		require.NotEqual(t, "CreateResource", c.Operation)
	}
	require.NotNil(t, f.record().Properties.UnconfirmedCreate)
}

// Test_Resend_Superseded checks that a worker whose operation a newer request replaced while it waited to send a call
// again sends nothing, for each kind of call.
func Test_Resend_Superseded(t *testing.T) {
	for _, op := range []string{records.OperationCreate, records.OperationUpdate, records.OperationDelete} {
		t.Run(op, func(t *testing.T) {
			f := newFixture(t)
			f.named = true
			f.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
			f.accept(op)
			since := time.Now()
			f.saveWith(func(rec *datamodel.AWSResource) { rec.Properties.Resend = &datamodel.AWSResend{Since: &since} })
			f.cc.Before["GetResourceRequestStatus"] = func() {
				delete(f.cc.Before, "GetResourceRequestStatus")
				f.saveWith(func(rec *datamodel.AWSResource) { rec.Properties.RequestToken = uuid.New().String() })
			}
			f.cc.Calls()

			method := v1.OperationPut
			if op == records.OperationDelete {
				method = v1.OperationDelete
			}
			result := f.run(method)
			require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
			for _, c := range f.cc.Calls() {
				require.Contains(t, []string{"GetResourceRequestStatus"}, c.Operation)
			}
		})
	}
}
