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

package codebuild

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/codebuild"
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
func newPolicyHandler(store *awsfake.CloudControl) (*ResourcePolicy, *policyFake) {
	api := newPolicyFake(store)
	h := NewResourcePolicy(api)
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

func Test_Suite_ResourcePolicy(t *testing.T) {
	schema, err := os.ReadFile("../../../../../aws/schemas/handwritten/aws-codebuild-resourcepolicy.json")
	require.NoError(t, err)
	properties := policyProps(testProject, projectPolicy)
	nativetest.Run(t, nativetest.Suite{
		TypeName:    resourcePolicyType,
		Schema:      string(schema),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h, _ := newPolicyHandler(store)
			return h
		},
		IdentifierProperty: "ResourceArn",
		Properties:         properties,
		Identifier:         testProject,
		Changed:            policyProps(testProject, sharingPolicy(testProject, "codebuild:BatchGetProjects")),
		CreateOnlyChange:   policyProps("arn:aws:codebuild:"+region+":"+policyAccount+":project/other", sharingPolicy("arn:aws:codebuild:"+region+":"+policyAccount+":project/other", "codebuild:BatchGetProjects")),
		// The policy as a template may write it: with whitespace, the account ID for its root ARN, the actions in
		// another order, and keys in another order.
		OtherForm: map[string]any{"Policy": `{
  "Version": "2012-10-17",
  "Statement": [{"Resource": "` + testProject + `", "Principal": {"AWS": ["111122223333"]}, "Effect": "Allow",
    "Action": ["codebuild:ListBuildsForProject", "codebuild:BatchGetProjects", "codebuild:BatchGetBuilds"]}]
}`},
		Invalid: []map[string]any{
			policyProps("arn:aws:codebuild:"+region+":"+policyAccount+":build/app:1", projectPolicy),
			policyProps("app", projectPolicy),
		},
		EmptyRejected: []string{"ResourceArn", "Policy"},
		API:           resourcePolicyAPI,
	})
}

func Test_ResourcePolicy_Equivalent(t *testing.T) {
	equivalent := NewResourcePolicy(nil).Options().Equivalent
	template := `{"Statement":[{"Effect":"Allow","Principal":{"AWS":["111122223333","444455556666"]},"Action":["codebuild:BatchGetProjects"],"Resource":"` + testProject + `"}]}`
	stored := `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::444455556666:root","arn:aws:iam::111122223333:root"]},"Action":"codebuild:BatchGetProjects","Resource":"` + testProject + `"}]}`
	require.True(t, equivalent("Policy", template, stored), "CodeBuild's form, with its default Version and the principals in another order")
	require.False(t, equivalent("Policy", sharingPolicy(testProject, "codebuild:BatchGetBuilds"), stored))
	require.False(t, equivalent("ResourceArn", stored, stored))
}

// Test_ResourcePolicy_OtherRegion checks that an ARN of another region is rejected before any call, because CodeBuild
// answers it only with "Resource ARN is invalid".
func Test_ResourcePolicy_OtherRegion(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	other := "arn:aws:codebuild:us-east-1:" + policyAccount + ":project/app"
	_, err := h.Read(t.Context(), region, other)
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "names a resource in us-east-1, but the deployment is in "+region)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(other, projectPolicy)})
	_ = requirePolicyFailure(t, err, native.OutcomeRejected, true)
	_ = requirePolicyFailure(t, h.Delete(t.Context(), region, other), native.OutcomeRejected, true)
	_, err = h.Read(t.Context(), region, "app")
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), `ResourceArn "app" of an AWS::CodeBuild::ResourcePolicy must be an ARN`)
	require.Empty(t, api.calls)
}

// Test_ResourcePolicy_Missing checks how the handler reports a project CodeBuild doesn't have: a read and a delete find
// nothing, and a create is a request AWS rejected.
func Test_ResourcePolicy_Missing(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	_, err := h.Read(t.Context(), region, missingProject)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), region, missingProject), native.ErrNotFound)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(missingProject, sharingPolicy(missingProject, "codebuild:BatchGetProjects"))})
	require.Equal(t, missingProject, id)
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), notFound)
}

// Test_ResourcePolicy_DeleteWithoutPolicy checks that a delete CodeBuild answers with success for a project with no
// policy finishes once a read finds none.
func Test_ResourcePolicy_DeleteWithoutPolicy(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	require.NoError(t, h.Delete(t.Context(), region, testProject))
	_, err := h.Progress(t.Context(), region, testProject, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_ResourcePolicy_ReadsUntilShown checks that a change reads until a read shows it, so the next deploy never
// reads the earlier policy, and that a change no read shows fails with an unknown outcome.
func Test_ResourcePolicy_ReadsUntilShown(t *testing.T) {
	store := awsfake.NewCloudControl()
	h, api := newPolicyHandler(store)
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testProject, projectPolicy)})
	require.NoError(t, err)
	require.Equal(t, []string{"PutResourcePolicy", "GetResourcePolicy", "GetResourcePolicy", "GetResourcePolicy"}, api.calls, "two stale reads, then the policy")

	changed := sharingPolicy(testProject, "codebuild:BatchGetBuilds")
	api.stale = map[string]*staleRead{}
	slow := &alwaysStale{policyFake: api}
	h.api = slow
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: testProject, Desired: policyProps(testProject, changed)})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeUnknown, false), "no read showed it")
}

// alwaysStale reads the policy CodeBuild had before the fake's last change.
type alwaysStale struct {
	*policyFake
}

func (a *alwaysStale) GetResourcePolicy(ctx context.Context, in *codebuild.GetResourcePolicyInput, opts ...func(*codebuild.Options)) (*codebuild.GetResourcePolicyOutput, error) {
	a.policyFake.mu.Lock()
	for _, s := range a.stale {
		s.reads = policyStaleReads
	}
	a.policyFake.mu.Unlock()
	return a.policyFake.GetResourcePolicy(ctx, in, opts...)
}

// Test_ResourcePolicy_PutKeepsIdentifier checks that a put whose answer UCP didn't get keeps the identifier, because
// CodeBuild may have set the policy, and that a throttled put applied nothing.
func Test_ResourcePolicy_PutKeepsIdentifier(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	api.errs["PutResourcePolicy"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testProject, projectPolicy)})
	require.Equal(t, testProject, id)
	require.False(t, errors.As(err, new(*native.Failure)), "the outcome is unknown: %v", err)

	api.errs["PutResourcePolicy"] = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: testProject, Desired: policyProps(testProject, projectPolicy)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_ResourcePolicy_CantList(t *testing.T) {
	h := NewResourcePolicy(nil)
	require.Equal(t, native.ListNone, h.Options().List)
	_, err := h.List(t.Context(), region)
	require.ErrorContains(t, err, resourcePolicyType)
}

// Test_ResourcePolicy_EmptyAnswers checks that a read CodeBuild answers with no policy finds none, and that a create
// without ResourceArn is rejected before any call.
func Test_ResourcePolicy_EmptyAnswers(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	h.api = &emptyPolicy{policyFake: api}
	_, err := h.Read(t.Context(), region, testProject)
	require.ErrorIs(t, err, native.ErrNotFound)

	h, api = newPolicyHandler(awsfake.NewCloudControl())
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: map[string]any{"Policy": projectPolicy}})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "ResourceArn of an AWS::CodeBuild::ResourcePolicy must be the ARN")
	_, err = h.Identifier(map[string]any{"ResourceArn": "arn:aws:s3:::app"})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), `ResourceArn "arn:aws:s3:::app" of an AWS::CodeBuild::ResourcePolicy must be the ARN`)
	require.Empty(t, api.calls)
}

// emptyPolicy answers every read with an empty policy.
type emptyPolicy struct {
	*policyFake
}

func (e *emptyPolicy) GetResourcePolicy(ctx context.Context, in *codebuild.GetResourcePolicyInput, opts ...func(*codebuild.Options)) (*codebuild.GetResourcePolicyOutput, error) {
	return &codebuild.GetResourcePolicyOutput{}, nil
}

// Test_ResourcePolicy_UnquotedCondition checks a policy whose Condition has an unquoted boolean and number, which
// CodeBuild stores as strings: the put's read shows it, so the create succeeds, and the stored form is unchanged.
func Test_ResourcePolicy_UnquotedCondition(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	policy := nativetest.WithUnquotedCondition(sharingPolicy(testProject, "codebuild:BatchGetProjects"))
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testProject, policy)})
	require.NoError(t, err)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Contains(t, got["Policy"], `"aws:SecureTransport":"true"`)
	require.True(t, h.Options().Equivalent("Policy", policy, got["Policy"]))
}
