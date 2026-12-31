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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// policyProjectInput names a project with no policy, policyReportGroupInput a report group with no policy, and
	// otherAccountInput the account the policies share them with.
	policyProjectInput     = "RADIUS_REC_CODEBUILD_PROJECT"
	policyReportGroupInput = "RADIUS_REC_CODEBUILD_REPORT_GROUP"
	otherAccountInput      = "RADIUS_REC_OTHER_ACCOUNT"
)

// replayPolicy returns the session for the cassette file, a handler that uses its AWS config, and the ID of the
// account the policies share with, which the cassette holds as awsreplay.OtherAccount.
func replayPolicy(t *testing.T, file string) (*awsreplay.Session, *ResourcePolicy, string) {
	s := awsreplay.New(t, file)
	other := s.Input(otherAccountInput)
	s.ScrubAccount(other)
	h := NewResourcePolicy(codebuild.NewFromConfig(s.Config(t.Context())))
	h.wait = func(_ context.Context, d time.Duration) { s.Wait(d) }
	return s, h, other
}

// Test_Replay_ResourcePolicy shares a project with another account, written as a template would write it, changes the
// actions it shares, and deletes the policy, against AWS's responses. CodeBuild returns the policy in its own form,
// which the handler counts as the template's.
func Test_Replay_ResourcePolicy(t *testing.T) {
	s, h, other := replayPolicy(t, "testdata/resourcepolicy.json")
	project := s.Input(policyProjectInput)
	template := `{
  "Version": "2012-10-17",
  "Statement": [{"Effect": "Allow", "Principal": {"AWS": ["` + other + `"]}, "Action": ["codebuild:BatchGetProjects", "codebuild:BatchGetBuilds"], "Resource": "` + project + `"}]
}`
	stored := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":["codebuild:BatchGetProjects","codebuild:BatchGetBuilds"],"Resource":"` + project + `"}]}`
	updated := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":["codebuild:BatchGetProjects","codebuild:BatchGetBuilds","codebuild:ListBuildsForProject"],"Resource":"` + project + `"}]}`
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: policyProps(project, template),
		Want:       policyProps(project, stored),
		Update:     policyProps(project, updated),
		Poll:       time.Second,
	}.Run(t)
	require.True(t, h.Options().Equivalent("Policy", template, stored), "CodeBuild's form of the policy is the template's")
}

// Test_Replay_ResourcePolicyErrors checks how the handler reports CodeBuild's answers, recorded from real calls: a
// read and a delete of a report group with no policy, a project CodeBuild doesn't have, a policy CodeBuild can't
// parse, and an action a report group can't share. Each change is a request AWS rejected and applied none of, and a
// read or delete of something CodeBuild doesn't have means AWS has no such policy.
func Test_Replay_ResourcePolicyErrors(t *testing.T) {
	s, h, other := replayPolicy(t, "testdata/resourcepolicyerrors.json")
	reportGroup, project := s.Input(policyReportGroupInput), s.Input(policyProjectInput)
	missing := project + "-missing"
	ctx := t.Context()
	region := awsreplay.Region

	// in runs call with only the permissions the schema lists for op, when recording.
	in := func(op string, call func()) {
		defer s.Scope(resourcePolicyType, op)()
		call()
	}

	in("read", func() {
		_, err := h.Read(ctx, region, reportGroup)
		require.ErrorIs(t, err, native.ErrNotFound, "a report group with no policy")
		_, err = h.Read(ctx, region, missing)
		require.ErrorIs(t, err, native.ErrNotFound, "a project CodeBuild doesn't have")
	})
	in("delete", func() {
		require.NoError(t, h.Delete(ctx, region, reportGroup), "CodeBuild answers a delete of no policy with success")
		_, err := h.Progress(ctx, region, reportGroup, native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.ErrorIs(t, h.Delete(ctx, region, missing), native.ErrNotFound)
	})
	in("create", func() {
		_, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(missing, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"`+other+`"},"Action":"codebuild:BatchGetProjects","Resource":"`+missing+`"}]}`)})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), notFound)
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(reportGroup, "not json")})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "Problem parsing given policy")
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(reportGroup, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"`+other+`"},"Action":"codebuild:BatchGetProjects","Resource":"`+reportGroup+`"}]}`)})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "not allowed for resource type")
	})
}
