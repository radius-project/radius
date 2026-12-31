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

package acmpca

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/acmpca"
	"github.com/aws/aws-sdk-go-v2/service/acmpca/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

func policyProps(resourceArn string, policy string) map[string]any {
	return map[string]any{"ResourceArn": resourceArn, "Policy": policy}
}

// newPolicyHandler returns a handler that doesn't wait between reads, and its fake.
func newPolicyHandler(store *awsfake.CloudControl) (*Policy, *policyFake) {
	api := newPolicyFake(store)
	h := NewPolicy(api)
	h.wait = func(context.Context, time.Duration) {}
	return h, api
}

// requirePolicyFailure requires err to be a native.Failure with outcome and clientError, and returns its message.
func requirePolicyFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, clientError, failure.ClientError, failure.Message)
	return failure.Message
}

func Test_Suite_Policy(t *testing.T) {
	schema, err := os.ReadFile("../../../../../aws/schemas/handwritten/aws-acmpca-policy.json")
	require.NoError(t, err)
	otherCA := "arn:aws:acm-pca:" + region + ":" + policyAccount + ":certificate-authority/66666666-7777-8888-9999-000000000000"
	nativetest.Run(t, nativetest.Suite{
		TypeName:    policyType,
		Schema:      string(schema),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h, _ := newPolicyHandler(store)
			return h
		},
		IdentifierProperty: "ResourceArn",
		Properties:         policyProps(testCA, caPolicy),
		Identifier:         testCA,
		Changed:            policyProps(testCA, sharingPolicy(testCA, "acm-pca:GetCertificate")),
		CreateOnlyChange:   policyProps(otherCA, sharingPolicy(otherCA, "acm-pca:GetCertificate")),
		// The policy as a template may write it: with whitespace, no Version, the account ID for its root ARN, a
		// statement object, the actions in another order, and keys in another order.
		OtherForm: map[string]any{"Policy": `{
  "Version": "2012-10-17",
  "Statement": {"Resource": "` + testCA + `", "Principal": {"AWS": ["111122223333"]}, "Effect": "Allow",
    "Action": ["acm-pca:RevokeCertificate", "acm-pca:IssueCertificate", "acm-pca:ListTags", "acm-pca:ListPermissions",
      "acm-pca:GetCertificateAuthorityCertificate", "acm-pca:GetCertificate", "acm-pca:DescribeCertificateAuthority"]}
}`},
		Invalid: []map[string]any{
			policyProps("arn:aws:acm-pca:::template/EndEntityCertificate/V1", caPolicy),
			policyProps(testCA[:len(testCA)-36]+"abc", caPolicy),
			policyProps("app", caPolicy),
		},
		EmptyRejected: []string{"ResourceArn", "Policy"},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*Policy).api.(*policyFake).hold(properties["ResourceArn"].(string))
		},
		BusyOperations: []native.Operation{native.OperationCreate, native.OperationUpdate},
		API:            policyAPI,
	})
}

func Test_Policy_Equivalent(t *testing.T) {
	equivalent := NewPolicy(nil).Options().Equivalent
	template := `{"Statement":[{"Effect":"Allow","Principal":{"AWS":["111122223333","444455556666"]},"Action":["acm-pca:GetCertificate"],"Resource":"` + testCA + `"}]}`
	stored := `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::444455556666:root","arn:aws:iam::111122223333:root"]},"Action":"acm-pca:GetCertificate","Resource":"` + testCA + `"}]}`
	require.True(t, equivalent("Policy", template, stored), "AWS's form, with its default Version and the principals in another order")
	require.False(t, equivalent("Policy", `{"Version":"2012-10-17","Statement":`+template[len(`{"Statement":`):], stored), "Version 2012-10-17 isn't AWS's default")
	require.False(t, equivalent("Policy", sharingPolicy(testCA, "acm-pca:ListTags"), stored))
	require.False(t, equivalent("ResourceArn", stored, stored))
}

// Test_Policy_OtherRegion checks that an ARN of another region is rejected before any call, because AWS answers it as
// a CA it doesn't have, and so are an identifier that isn't an ARN and a create with no ResourceArn.
func Test_Policy_OtherRegion(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	other := "arn:aws:acm-pca:us-east-1:" + policyAccount + ":certificate-authority/11111111-2222-3333-4444-555555555555"
	_, err := h.Read(t.Context(), region, other)
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "names a resource in us-east-1, but the deployment is in "+region)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(other, caPolicy)})
	_ = requirePolicyFailure(t, err, native.OutcomeRejected, true)
	_ = requirePolicyFailure(t, h.Delete(t.Context(), region, other), native.OutcomeRejected, true)
	_, err = h.Read(t.Context(), region, "app")
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), `ResourceArn "app" of an AWS::ACMPCA::Policy must be an ARN`)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: map[string]any{"Policy": caPolicy}})
	require.Empty(t, id)
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "ResourceArn of an AWS::ACMPCA::Policy must be the ARN")
	_, err = h.Identifier(map[string]any{"ResourceArn": "arn:aws:s3:::app"})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), `ResourceArn "arn:aws:s3:::app" of an AWS::ACMPCA::Policy must be the ARN`)
	require.Empty(t, api.calls)
}

// Test_Policy_Missing checks how the handler reports a CA AWS doesn't have: a read and a delete find nothing, and a
// create is a request AWS rejected.
func Test_Policy_Missing(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	_, err := h.Read(t.Context(), region, missingCA)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), region, missingCA), native.ErrNotFound)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(missingCA, sharingPolicy(missingCA, "acm-pca:GetCertificate"))})
	require.Equal(t, missingCA, id)
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), notFound)
}

// Test_Policy_DeleteWithoutPolicy checks that a delete AWS answers with success for a CA with no policy finishes once
// a read finds none.
func Test_Policy_DeleteWithoutPolicy(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	require.NoError(t, h.Delete(t.Context(), region, testCA))
	_, err := h.Progress(t.Context(), region, testCA, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_Policy_CAStatus checks that a change waits while AWS is still creating the CA, and fails with AWS's answer for
// a CA it failed to create, reading the CA's status only after AWS rejects the change.
func Test_Policy_CAStatus(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	api.status[testCA] = types.CertificateAuthorityStatusCreating
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, "is CREATING")
	require.ErrorAs(t, h.Delete(t.Context(), region, testCA), &notReady)
	require.Equal(t, []string{"PutPolicy", "DescribeCertificateAuthority", "DeletePolicy", "DescribeCertificateAuthority"}, api.calls)

	api.status[testCA] = types.CertificateAuthorityStatusFailed
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: testCA, Desired: policyProps(testCA, caPolicy)})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), invalidState)
	require.Contains(t, requirePolicyFailure(t, h.Delete(t.Context(), region, testCA), native.OutcomeRejected, true), invalidState)

	// A CA whose status can't be read is no reason to wait.
	api.status[testCA] = types.CertificateAuthorityStatusCreating
	api.errs["DescribeCertificateAuthority"] = errors.New("connection reset")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), invalidState)

	// A throttled status read leaves the answer open, so the change is throttled, not rejected as invalid.
	api.errs["DescribeCertificateAuthority"] = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled, failure.Message)
	require.False(t, failure.ClientError)
}

// Test_Policy_Busy checks that a change waits while another change of the CA's policy is in flight, or another change
// to the CA is going on, but not when AWS answers so to a retry, whose earlier attempt may have made the change.
func Test_Policy_Busy(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	free := api.hold(testCA)
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, "in flight")
	free()

	api.errs["DeletePolicy"] = policyError(concurrentModification, "A previous update to your private CA is still ongoing.")
	require.ErrorAs(t, h.Delete(t.Context(), region, testCA), &notReady)
	require.Contains(t, notReady.Reason, "still going on")

	api.errs["PutPolicy"] = &retry.MaxAttemptsError{Attempt: 2, Err: policyError(invalidPolicy, inflightPolicy+" There is an existing policy inflight for resource: "+testCA)}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeUnknown, false), "earlier attempt")

	api.errs["PutPolicy"] = policyError(invalidPolicy, "InvalidPolicy: Only the Allow effect is supported")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "Allow effect")
}

// Test_Policy_ReadsUntilShown checks that a change reads until a read shows it, so the next deploy never reads the
// earlier policy, and that a change no read shows fails with an unknown outcome.
func Test_Policy_ReadsUntilShown(t *testing.T) {
	store := awsfake.NewCloudControl()
	h, api := newPolicyHandler(store)
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	require.NoError(t, err)
	require.Equal(t, []string{"PutPolicy", "GetPolicy", "GetPolicy", "GetPolicy"}, api.calls, "two stale reads, then the policy")

	api.stale = map[string]*staleRead{}
	h.api = &alwaysStale{policyFake: api}
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: testCA, Desired: policyProps(testCA, sharingPolicy(testCA, "acm-pca:ListTags"))})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeUnknown, false), "no read showed it")
}

// alwaysStale reads the policy AWS had before the fake's last change.
type alwaysStale struct {
	*policyFake
}

func (a *alwaysStale) GetPolicy(ctx context.Context, in *acmpca.GetPolicyInput, opts ...func(*acmpca.Options)) (*acmpca.GetPolicyOutput, error) {
	a.policyFake.mu.Lock()
	for _, s := range a.stale {
		s.reads = policyStaleReads
	}
	a.policyFake.mu.Unlock()
	return a.policyFake.GetPolicy(ctx, in, opts...)
}

// Test_Policy_PutKeepsIdentifier checks that a put whose answer UCP didn't get keeps the identifier, because AWS may
// have set the policy, and that a throttled put applied nothing.
func Test_Policy_PutKeepsIdentifier(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	api.errs["PutPolicy"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, caPolicy)})
	require.Equal(t, testCA, id)
	require.False(t, errors.As(err, new(*native.Failure)), "the outcome is unknown: %v", err)

	api.errs["PutPolicy"] = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: testCA, Desired: policyProps(testCA, caPolicy)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_Policy_CantList(t *testing.T) {
	h := NewPolicy(nil)
	require.Equal(t, native.ListNone, h.Options().List)
	_, err := h.List(t.Context(), region)
	require.ErrorContains(t, err, policyType)
}

// Test_Policy_UnquotedCondition checks a policy whose Condition has an unquoted boolean and number, which AWS stores
// as strings: the put's read shows it, so the create succeeds, and the stored form is unchanged.
func Test_Policy_UnquotedCondition(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	policy := nativetest.WithUnquotedCondition(sharingPolicy(testCA, "acm-pca:GetCertificate"))
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testCA, policy)})
	require.NoError(t, err)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Contains(t, got["Policy"], `"aws:SecureTransport":"true"`)
	require.True(t, h.Options().Equivalent("Policy", policy, got["Policy"]))
}
