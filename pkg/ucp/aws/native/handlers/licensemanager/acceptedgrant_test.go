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

package licensemanager

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awslicensemanager "github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const grantTestRegion = "us-west-2"

// handWritten returns the hand-written schema or metadata file.
func handWritten(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// createRequest returns the create of properties, with a client token of its own for each grant, as UCP gives each
// create.
func createRequest(properties map[string]any) native.CreateRequest {
	arn, _ := properties["GrantArn"].(string)
	return native.CreateRequest{Region: grantTestRegion, Properties: properties, ClientToken: "token-" + arn}
}

// updateRequest returns the update from current to desired, with the patch UCP would compute.
func updateRequest(t *testing.T, identifier string, current map[string]any, desired map[string]any) native.UpdateRequest {
	patch, err := jsondiff.Compare(current, desired)
	require.NoError(t, err)
	return native.UpdateRequest{Region: grantTestRegion, Identifier: identifier, Current: current, Desired: desired, Patch: patch}
}

// grantProps returns the template that accepts and activates grantTestARN, with changes, where a nil value removes the
// property.
func grantProps(changes map[string]any) map[string]any {
	out := map[string]any{"GrantArn": grantTestARN, "Status": "ACTIVE"}
	maps.Copy(out, changes)
	for k, v := range out {
		if v == nil {
			delete(out, k)
		}
	}
	return out
}

func newGrantHandler() (*AcceptedGrant, *grantFake) {
	store := awsfake.NewCloudControl()
	addGrants(store)
	f := newGrantFake(store)
	return NewAcceptedGrant(f, f), f
}

// requireOutcome checks that err is a failure with outcome, and whether it is a client error.
func requireOutcome(t *testing.T, err error, outcome native.Outcome, client bool) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
}

func Test_Suite_AcceptedGrant(t *testing.T) {
	nativetest.Run(t, grantSuite(t))
}

// grantSuite returns the shared suite's configuration for AcceptedGrant.
func grantSuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    acceptedGrantType,
		Schema:      handWritten(t, "aws-licensemanager-acceptedgrant.json"),
		Metadata:    handWritten(t, "aws-licensemanager-acceptedgrant.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addGrants(store)
			f := newGrantFake(store)
			return NewAcceptedGrant(f, f)
		},
		IdentifierProperty: "GrantArn",
		Properties:         grantProps(nil),
		Identifier:         grantTestARN,
		Changed:            grantProps(map[string]any{"Status": "DISABLED"}),
		CreateOnlyChange:   grantProps(map[string]any{"GrantArn": grantTestOther}),
		// A rejected grant can't be accepted again.
		CreateFails: true,
		Invalid: []map[string]any{
			grantProps(map[string]any{"GrantArn": "arn:aws:license-manager::210987654321:grant:g-0123456789ABCDEF0123456789ABCDE0"}),
			grantProps(map[string]any{"GrantArn": "arn:aws:license-manager::210987654321:grant:G-0123456789abcdef0123456789abcde0"}),
			grantProps(map[string]any{"GrantArn": "arn:aws:license-manager::210987654321:grant:g-0123456789abcdef0123456789abcd"}),
			grantProps(map[string]any{"GrantArn": "arn:aws:license-manager:us-west-2:210987654321:grant:g-0123456789abcdef0123456789abcde0"}),
			grantProps(map[string]any{"GrantArn": grantTestLicense}),
			grantProps(map[string]any{"GrantArn": 7}),
			grantProps(map[string]any{"Status": "PENDING_ACCEPT"}),
			grantProps(map[string]any{"Status": "REJECTED"}),
			grantProps(map[string]any{"Status": "active"}),
			grantProps(map[string]any{"Status": true}),
			grantProps(map[string]any{"Status": nil}),
		},
		EmptyRejected: []string{"GrantArn", "Status"},
		API:           acceptedGrantAPI,
	}
}

// Test_AcceptedGrant_RedeployActivates checks, through UCP, that a deploy after an accept whose activation failed sets
// the template's Status, and that a template without Status gets 400 before UCP calls AWS. AWS accepts a grant as
// DISABLED, and UCP updates only what a template sets.
func Test_AcceptedGrant_RedeployActivates(t *testing.T) {
	for _, status := range []string{"ACTIVE", "DISABLED"} {
		t.Run(status, func(t *testing.T) {
			var api *grantFake
			s := grantSuite(t)
			s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
				addGrants(store)
				api = newGrantFake(store)
				return NewAcceptedGrant(api, api)
			}
			d := nativetest.NewDeployment(t, s)
			template := grantProps(map[string]any{"Status": status})
			api.errs["CreateGrantVersion"] = grantFault("ThrottlingException", "Rate exceeded")
			code, _ := d.Put(template)
			if status == "ACTIVE" {
				require.Equal(t, http.StatusTooManyRequests, code, "AWS accepted the grant but throttled its activation")
				require.Equal(t, "DISABLED", api.store.Resource(acceptedGrantType, grantTestARN)["Status"])
			}
			api.errs["CreateGrantVersion"] = nil
			d.Deploy(template)
			require.Equal(t, status, api.store.Resource(acceptedGrantType, grantTestARN)["Status"])

			calls := api.calls["AcceptGrant"]
			code, _ = d.Put(grantProps(map[string]any{"Status": nil}))
			require.Equal(t, http.StatusBadRequest, code)
			require.Equal(t, calls, api.calls["AcceptGrant"])
			require.Equal(t, status, api.store.Resource(acceptedGrantType, grantTestARN)["Status"], "a template without Status changes nothing")
		})
	}
}

func Test_AcceptedGrant_Create(t *testing.T) {
	h, api := newGrantHandler()
	id, err := h.Create(t.Context(), createRequest(grantProps(nil)))
	require.NoError(t, err)
	require.Equal(t, grantTestARN, id)
	require.Equal(t, 1, api.calls["CreateGrantVersion"], "AWS accepts a grant as DISABLED, so the create activates it")
	progress, err := h.Progress(t.Context(), grantTestRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: "ACTIVE"}, progress)
	properties, err := h.Read(t.Context(), grantTestRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"GrantArn":          grantTestARN,
		"Status":            "ACTIVE",
		"GrantName":         "grant-e0",
		"LicenseArn":        grantTestLicense,
		"ParentArn":         grantTestLicense,
		"GrantedOperations": []any{"CheckoutLicense", "ListPurchasedLicenses"},
	}, properties)

	id, err = h.Create(t.Context(), createRequest(grantProps(nil)))
	require.NoError(t, err, "a grant the account accepted already needs no accept")
	require.Equal(t, grantTestARN, id)
	require.Equal(t, 1, api.calls["CreateGrantVersion"], "the grant has the template's status")

	id, err = h.Create(t.Context(), createRequest(grantProps(map[string]any{"GrantArn": grantTestOther, "Status": "DISABLED"})))
	require.NoError(t, err)
	require.Equal(t, grantTestOther, id)
	require.Equal(t, 1, api.calls["CreateGrantVersion"], "an accepted grant is DISABLED already")

	for name, tc := range map[string]struct {
		arn  string
		code string
	}{
		"missing":   {grantTestMissing, grantInvalid},
		"rejected":  {grantTestRejected, grantInvalid},
		"elsewhere": {grantTestElsewhere, grantInvalid},
		"outbound":  {grantTestOutbound, grantDenied},
	} {
		t.Run(name, func(t *testing.T) {
			id, err := h.Create(t.Context(), createRequest(grantProps(map[string]any{"GrantArn": tc.arn})))
			require.Empty(t, id, "AWS accepted nothing")
			requireOutcome(t, err, native.OutcomeRejected, true)
			require.ErrorContains(t, err, tc.code)
		})
	}

	_, err = h.Create(t.Context(), createRequest(map[string]any{}))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), createRequest(grantProps(map[string]any{"Status": "PENDING_ACCEPT"})))
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// Test_AcceptedGrant_CreateFails checks what a create returns when a call after the accept fails, or the accept's
// outcome is unknown.
func Test_AcceptedGrant_CreateFails(t *testing.T) {
	h, api := newGrantHandler()
	api.errs["CreateGrantVersion"] = grantFault("ThrottlingException", "Rate exceeded")
	id, err := h.Create(t.Context(), createRequest(grantProps(nil)))
	require.Equal(t, grantTestARN, id, "AWS accepted the grant")
	requireOutcome(t, err, native.OutcomePartial, false)
	require.ErrorContains(t, err, "Deploy again")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)

	// The next deploy reads the grant as accepted, and the update activates it.
	current, err := h.Read(t.Context(), grantTestRegion, grantTestARN)
	require.NoError(t, err)
	require.Equal(t, "DISABLED", current["Status"])
	api.errs["CreateGrantVersion"] = nil
	require.NoError(t, h.Update(t.Context(), updateRequest(t, grantTestARN, current, grantProps(nil))))

	h, api = newGrantHandler()
	api.errs["AcceptGrant"] = errors.New("connection reset")
	id, err = h.Create(t.Context(), createRequest(grantProps(nil)))
	require.Equal(t, grantTestARN, id, "AWS may have accepted the grant")
	require.False(t, errors.As(err, new(*native.Failure)))

	api.errs["AcceptGrant"] = grantFault("ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), createRequest(grantProps(nil)))
	require.Empty(t, id)
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

// acceptedOnAccept answers an accept as if another attempt accepted the grant just before it, and activated it.
type acceptedOnAccept struct {
	*grantFake
}

func (a *acceptedOnAccept) AcceptGrant(ctx context.Context, in *awslicensemanager.AcceptGrantInput, opts ...func(*awslicensemanager.Options)) (*awslicensemanager.AcceptGrantOutput, error) {
	if _, err := a.grantFake.AcceptGrant(ctx, in, opts...); err != nil {
		return nil, err
	}
	a.set(aws.ToString(in.GrantArn), "ACTIVE")
	return nil, grantFault(grantInvalid, "The grant "+aws.ToString(in.GrantArn)+" can only be accepted while it is in PENDING_ACCEPT status")
}

func Test_AcceptedGrant_CreateRace(t *testing.T) {
	_, api := newGrantHandler()
	h := NewAcceptedGrant(&acceptedOnAccept{grantFake: api}, api)
	id, err := h.Create(t.Context(), createRequest(grantProps(map[string]any{"Status": "DISABLED"})))
	require.NoError(t, err)
	require.Equal(t, grantTestARN, id)
	properties, err := h.Read(t.Context(), grantTestRegion, id)
	require.NoError(t, err)
	require.Equal(t, "DISABLED", properties["Status"], "the create sets the template's status on the grant another attempt accepted")
}

func Test_AcceptedGrant_Read(t *testing.T) {
	h, api := newGrantHandler()
	for _, arn := range []string{grantTestARN, grantTestRejected, grantTestMissing, grantTestElsewhere} {
		_, err := h.Read(t.Context(), grantTestRegion, arn)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted", arn)
	}
	api.store.Put(acceptedGrantType, grantTestOutbound, map[string]any{"GrantArn": grantTestOutbound, "Status": "ACTIVE"})
	_, err := h.Read(t.Context(), grantTestRegion, grantTestOutbound)
	require.ErrorIs(t, err, native.ErrNotFound, "another account accepted the grant this account gave")

	_, err = h.Read(t.Context(), grantTestRegion, "arn:aws:license-manager::210987654321:grant:g-ABC")
	requireOutcome(t, err, native.OutcomeRejected, true)

	_, err = h.Create(t.Context(), createRequest(grantProps(nil)))
	require.NoError(t, err)
	api.set(grantTestElsewhere, "ACTIVE")
	resources, err := h.List(t.Context(), grantTestRegion)
	require.NoError(t, err)
	require.Len(t, resources, 1, "AWS lists grants of every Region, and grants the account gave")
	require.Equal(t, grantTestARN, resources[0].Identifier)
	require.Equal(t, "ACTIVE", resources[0].Properties["Status"])

	api.errs["GetCallerIdentity"] = errors.New("sts down")
	_, err = h.Read(t.Context(), grantTestRegion, grantTestARN)
	require.ErrorContains(t, err, "sts down")
	_, err = h.List(t.Context(), grantTestRegion)
	require.ErrorContains(t, err, "sts down")
	api.errs["GetCallerIdentity"] = nil
	api.errs["ListReceivedGrants"] = grantFault("ThrottlingException", "Rate exceeded")
	_, err = h.List(t.Context(), grantTestRegion)
	require.ErrorContains(t, err, "ThrottlingException")
}

// Test_AcceptedGrant_ListPages checks that List reads every page.
func Test_AcceptedGrant_ListPages(t *testing.T) {
	h, api := newGrantHandler()
	paged := &pagedGrants{grantFake: api}
	h.api = paged
	for _, arn := range []string{grantTestARN, grantTestOther} {
		_, err := h.Create(t.Context(), createRequest(grantProps(map[string]any{"GrantArn": arn})))
		require.NoError(t, err)
	}
	resources, err := h.List(t.Context(), grantTestRegion)
	require.NoError(t, err)
	require.Len(t, resources, 2)
	require.Greater(t, paged.pages, 2)
}

// pagedGrants lists one grant per page.
type pagedGrants struct {
	*grantFake
	pages int
}

func (p *pagedGrants) ListReceivedGrants(ctx context.Context, in *awslicensemanager.ListReceivedGrantsInput, opts ...func(*awslicensemanager.Options)) (*awslicensemanager.ListReceivedGrantsOutput, error) {
	p.pages++
	in.MaxResults = aws.Int32(1)
	return p.grantFake.ListReceivedGrants(ctx, in, opts...)
}

func Test_AcceptedGrant_Update(t *testing.T) {
	h, api := newGrantHandler()
	_, err := h.Create(t.Context(), createRequest(grantProps(map[string]any{"Status": "DISABLED"})))
	require.NoError(t, err)
	current, err := h.Read(t.Context(), grantTestRegion, grantTestARN)
	require.NoError(t, err)
	require.Equal(t, "DISABLED", current["Status"])

	require.NoError(t, h.Update(t.Context(), updateRequest(t, grantTestARN, current, grantProps(nil))))
	properties, err := h.Read(t.Context(), grantTestRegion, grantTestARN)
	require.NoError(t, err)
	require.Equal(t, "ACTIVE", properties["Status"], "removing the status activates the grant")
	progress, err := h.Progress(t.Context(), grantTestRegion, grantTestARN, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	calls := api.calls["CreateGrantVersion"]
	require.NoError(t, h.Update(t.Context(), updateRequest(t, grantTestARN, properties, grantProps(map[string]any{"Status": "ACTIVE"}))))
	require.Equal(t, calls, api.calls["CreateGrantVersion"], "an update that changes nothing makes no call")

	// The grant got the template's status outside Radius after UCP read it.
	require.NoError(t, h.Update(t.Context(), updateRequest(t, grantTestARN, current, grantProps(nil))))
	require.Equal(t, calls+1, api.calls["CreateGrantVersion"])

	api.store.Remove(acceptedGrantType, grantTestARN)
	err = h.Update(t.Context(), updateRequest(t, grantTestARN, properties, grantProps(map[string]any{"Status": "DISABLED"})))
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.ErrorContains(t, err, grantInvalid, "a grant rejected outside Radius takes no version")

	err = h.Update(t.Context(), updateRequest(t, grantTestARN, properties, grantProps(map[string]any{"Status": 1})))
	requireOutcome(t, err, native.OutcomeRejected, true)
}

func Test_AcceptedGrant_Delete(t *testing.T) {
	h, api := newGrantHandler()
	require.ErrorIs(t, h.Delete(t.Context(), grantTestRegion, grantTestARN), native.ErrNotFound, "a grant pending acceptance has no acceptance to delete")
	require.ErrorIs(t, h.Delete(t.Context(), grantTestRegion, grantTestMissing), native.ErrNotFound)
	require.Zero(t, api.calls["RejectGrant"])

	_, err := h.Create(t.Context(), createRequest(grantProps(nil)))
	require.NoError(t, err)
	progress, err := h.Progress(t.Context(), grantTestRegion, grantTestARN, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "ACTIVE", Waiting: "REJECTED"}, progress)
	require.NoError(t, h.Delete(t.Context(), grantTestRegion, grantTestARN))
	_, err = h.Progress(t.Context(), grantTestRegion, grantTestARN, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	// The grantor deletes the grant between the read and the reject.
	_, err = h.Create(t.Context(), createRequest(grantProps(map[string]any{"GrantArn": grantTestOther})))
	require.NoError(t, err)
	racing := NewAcceptedGrant(&endedOnReject{grantFake: api}, api)
	require.ErrorIs(t, racing.Delete(t.Context(), grantTestRegion, grantTestOther), native.ErrNotFound)

	h2, api2 := newGrantHandler()
	_, err = h2.Create(t.Context(), createRequest(grantProps(nil)))
	require.NoError(t, err)
	api2.errs["RejectGrant"] = grantFault(grantInvalid, "Grants can only be rejected in [PENDING_ACCEPT, DISABLED] status.")
	err = h2.Delete(t.Context(), grantTestRegion, grantTestARN)
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// endedOnReject answers a reject as if the grantor deleted the grant just before it.
type endedOnReject struct {
	*grantFake
}

func (e *endedOnReject) RejectGrant(ctx context.Context, in *awslicensemanager.RejectGrantInput, opts ...func(*awslicensemanager.Options)) (*awslicensemanager.RejectGrantOutput, error) {
	e.set(aws.ToString(in.GrantArn), "DELETED")
	return nil, grantFault(grantInvalid, "Grants can only be rejected in [PENDING_ACCEPT, DISABLED] status.")
}

// Test_DeleteReadRejected checks that a delete whose read before the call fails with a 4xx AWS's model doesn't list,
// whose fault the SDK leaves unknown, is a client failure that applied nothing, so UCP answers 400 rather than 500.
func Test_DeleteReadRejected(t *testing.T) {
	h, api := newGrantHandler()
	api.errs["GetGrant"] = &smithy.OperationError{
		ServiceID:     "License Manager",
		OperationName: "GetGrant",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"},
		},
	}
	err := h.Delete(t.Context(), grantTestRegion, grantTestARN)
	require.ErrorContains(t, err, "AccessDeniedException")
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// Test_AcceptedGrant_RetriedAccept checks that a create reads the grant after AWS answers a retried accept with an
// error, and finishes when an earlier attempt, whose response was lost, accepted it.
func Test_AcceptedGrant_RetriedAccept(t *testing.T) {
	_, api := newGrantHandler()
	h := NewAcceptedGrant(&lostAccept{grantFake: api}, api)
	id, err := h.Create(t.Context(), createRequest(grantProps(nil)))
	require.NoError(t, err)
	require.Equal(t, grantTestARN, id)
	require.Equal(t, "ACTIVE", api.store.Resource(acceptedGrantType, grantTestARN)["Status"])
}

// lostAccept applies an accept, then answers as AWS answers the SDK's retry of an accept whose response was lost.
type lostAccept struct {
	*grantFake
}

func (l *lostAccept) AcceptGrant(ctx context.Context, in *awslicensemanager.AcceptGrantInput, opts ...func(*awslicensemanager.Options)) (*awslicensemanager.AcceptGrantOutput, error) {
	if _, err := l.grantFake.AcceptGrant(ctx, in, opts...); err != nil {
		return nil, err
	}
	return nil, &retry.MaxAttemptsError{Attempt: 2, Err: grantFault(grantInvalid, "Grant is not in PENDING_ACCEPT status.")}
}
