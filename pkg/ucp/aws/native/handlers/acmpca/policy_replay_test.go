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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/acmpca"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// caInput names a CA with no policy, and otherAccountInput the account the policies share it with.
	caInput           = "RADIUS_REC_ACMPCA_CA"
	otherAccountInput = "RADIUS_REC_OTHER_ACCOUNT"
)

// replayPolicy returns the session for the cassette file, a handler that uses its AWS config, the CA's ARN, and the ID
// of the account the policies share with, which the cassette holds as awsreplay.OtherAccount.
func replayPolicy(t *testing.T, file string) (*awsreplay.Session, *Policy, string, string) {
	s := awsreplay.New(t, file)
	other := s.Input(otherAccountInput)
	s.ScrubAccount(other)
	h := NewPolicy(acmpca.NewFromConfig(s.Config(t.Context())))
	h.wait = func(_ context.Context, d time.Duration) { s.Wait(d) }
	return s, h, s.Input(caInput), other
}

// Test_Replay_Policy shares a CA with another account, written as a template would write it, changes what it shares,
// and deletes the policy, against AWS's responses. AWS returns the policy in its own form, which the handler counts
// as the template's.
func Test_Replay_Policy(t *testing.T) {
	s, h, ca, other := replayPolicy(t, "testdata/policy.json")
	template := `{
  "Version": "2012-10-17",
  "Statement": [{"Effect": "Allow", "Principal": {"AWS": ["` + other + `"]}, "Action": ["acm-pca:DescribeCertificateAuthority", "acm-pca:GetCertificate"], "Resource": "` + ca + `"}]
}`
	stored := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":["acm-pca:DescribeCertificateAuthority","acm-pca:GetCertificate"],"Resource":"` + ca + `"}]}`
	updated := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":"acm-pca:IssueCertificate","Resource":"` + ca + `",` +
		`"Condition":{"StringEquals":{"acm-pca:TemplateArn":"arn:aws:acm-pca:::template/EndEntityCertificate/V1"}}}]}`
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: policyProps(ca, template),
		Want:       policyProps(ca, stored),
		Update:     policyProps(ca, updated),
		Poll:       time.Second,
	}.Run(t)
	require.True(t, h.Options().Equivalent("Policy", template, stored), "AWS's form of the policy is the template's")
}

// Test_Replay_PolicyErrors checks how the handler reports AWS's answers, recorded from real calls: a read and a delete
// of a CA with no policy, a CA AWS doesn't have, a policy AWS can't parse, a Deny statement, and an action a CA can't
// share. Each change is a request AWS rejected and applied none of, and a read or delete of something AWS doesn't have
// means AWS has no such policy.
func Test_Replay_PolicyErrors(t *testing.T) {
	s, h, ca, other := replayPolicy(t, "testdata/policyerrors.json")
	missing := ca[:len(ca)-12] + "000000000000"
	ctx := t.Context()
	region := awsreplay.Region
	statement := func(resource string, effect string, action string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"` + effect + `","Principal":{"AWS":"` + other + `"},"Action":"` + action + `","Resource":"` + resource + `"}]}`
	}

	// in runs call with only the permissions the schema lists for op, when recording.
	in := func(op string, call func()) {
		defer s.Scope(policyType, op)()
		call()
	}

	in("read", func() {
		_, err := h.Read(ctx, region, ca)
		require.ErrorIs(t, err, native.ErrNotFound, "a CA with no policy")
		_, err = h.Read(ctx, region, missing)
		require.ErrorIs(t, err, native.ErrNotFound, "a CA AWS doesn't have")
	})
	in("delete", func() {
		require.NoError(t, h.Delete(ctx, region, ca), "AWS answers a delete of no policy with success")
		_, err := h.Progress(ctx, region, ca, native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.ErrorIs(t, h.Delete(ctx, region, missing), native.ErrNotFound)
	})
	in("create", func() {
		_, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(missing, statement(missing, "Allow", "acm-pca:GetCertificate"))})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), notFound)
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(ca, "not json")})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), invalidPolicy)
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(ca, statement(ca, "Deny", "acm-pca:GetCertificate"))})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "Only the Allow effect is supported")
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(ca, statement(ca, "Allow", "acm-pca:DeleteCertificateAuthority"))})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "not allowed for resource type")
	})
}
