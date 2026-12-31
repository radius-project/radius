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

package ses

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ses"
	"github.com/aws/aws-sdk-go-v2/service/ses/types"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_EmailIdentityPolicy_Equivalent checks that a Policy in SES's form counts as the template's, with SES's default
// Version, and that no other property does (see awsapi.SamePolicy).
func Test_EmailIdentityPolicy_Equivalent(t *testing.T) {
	const template = `{"Statement":[{"Effect":"Allow","Principal":{"AWS":"111122223333"},"Action":["ses:SendEmail"],"Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`
	const stored = `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Action":"ses:SendEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`
	equivalent := NewEmailIdentityPolicy(nil).Options().Equivalent
	require.True(t, equivalent("Policy", template, stored))
	require.False(t, equivalent("Policy", strings.Replace(template, "SendEmail", "SendRawEmail", 1), stored))
	require.False(t, equivalent("PolicyName", stored, stored))
}

// Test_CreateProgress_ReadsOnce checks that a create's progress reads once and returns ErrNotFound while reads still
// miss a new policy or topic, so UCP decides whether SES may not show it yet, and is done once a read shows it.
func Test_CreateProgress_ReadsOnce(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		name   string
		read   string
		create func(t *testing.T, api *fakeAPI) (native.Handler, string)
	}{
		{"policy", "GetEmailIdentityPolicies", func(t *testing.T, api *fakeAPI) (native.Handler, string) {
			_, err := api.CreateEmailIdentityPolicy(ctx, &sesv2.CreateEmailIdentityPolicyInput{EmailIdentity: aws.String(testIdentity), PolicyName: aws.String("p1"), Policy: aws.String(testPolicy(testIdentity))})
			require.NoError(t, err)
			return NewEmailIdentityPolicy(api), testIdentity + "|p1"
		}},
		{"notification topic", "GetIdentityNotificationAttributes", func(t *testing.T, api *fakeAPI) (native.Handler, string) {
			_, err := api.SetIdentityNotificationTopic(ctx, &ses.SetIdentityNotificationTopicInput{Identity: aws.String(testIdentity), NotificationType: types.NotificationTypeBounce, SnsTopic: aws.String(topicA)})
			require.NoError(t, err)
			return NewIdentityNotificationTopic(api), testIdentity + "|Bounce"
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := newFakeAPI(awsfake.NewCloudControl())
			h, identifier := c.create(t, api)
			for range staleReads {
				api.calls = nil
				_, err := h.Progress(ctx, region, identifier, native.OperationCreate)
				require.ErrorIs(t, err, native.ErrNotFound)
				require.Equal(t, []string{c.read}, api.calls, "progress reads once")
			}
			progress, err := h.Progress(ctx, region, identifier, native.OperationCreate)
			require.NoError(t, err)
			require.True(t, progress.Done)
		})
	}
}

func Test_EmailIdentityPolicy_Identifier(t *testing.T) {
	h := NewEmailIdentityPolicy(nil)
	identifier, err := h.Identifier(identityPolicy("p-1_A", testPolicy(testIdentity)))
	require.NoError(t, err)
	require.Equal(t, testIdentity+"|p-1_A", identifier)

	for _, properties := range []map[string]any{
		identityPolicy("bad.name", "{}"),
		identityPolicy("a|b", "{}"),
		with(identityPolicy("p1", "{}"), map[string]any{"EmailIdentity": identityARN(testIdentity)}),
		with(identityPolicy("p1", "{}"), map[string]any{"EmailIdentity": "a|b@example.com"}),
	} {
		_, err := h.Identifier(properties)
		requireRejected(t, err, "")
	}
}

func Test_EmailIdentityPolicy_UpdateRejected(t *testing.T) {
	ctx := t.Context()
	h := NewEmailIdentityPolicy(newFakeAPI(awsfake.NewCloudControl()))
	h.wait = noWait
	current := identityPolicy("p1", testPolicy(testIdentity))
	identifier, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: current})
	require.NoError(t, err)

	err = h.Update(ctx, native.UpdateRequest{Region: region, Identifier: identifier, Current: current, Desired: identityPolicy("p1", "not json")})
	requireRejected(t, err, "Unable to parse policy")
	err = h.Update(ctx, native.UpdateRequest{Region: region, Identifier: identifier, Current: current, Desired: with(current, map[string]any{"Policy": nil})})
	requireRejected(t, err, "set Policy")
	got, err := h.Read(ctx, region, identifier)
	require.NoError(t, err)
	require.Equal(t, current, got)
}

func Test_Handlers_CantList(t *testing.T) {
	for _, h := range []native.Handler{NewEmailIdentityPolicy(nil), NewIdentityNotificationTopic(nil), NewDedicatedIPAssignment(nil)} {
		require.Equal(t, native.ListNone, h.Options().List)
		_, err := h.List(t.Context(), region)
		require.ErrorContains(t, err, h.TypeName())
	}
}

// Test_EmailIdentityPolicy_UnquotedCondition checks a policy whose Condition has an unquoted boolean and number, which
// SES stores as strings: the create's read shows it, so the create succeeds, and the stored form is unchanged.
func Test_EmailIdentityPolicy_UnquotedCondition(t *testing.T) {
	h := NewEmailIdentityPolicy(newFakeAPI(awsfake.NewCloudControl()))
	h.wait = noWait
	policy := nativetest.WithUnquotedCondition(testPolicy(testIdentity))
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: identityPolicy("p1", policy)})
	require.NoError(t, err)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Contains(t, got["Policy"], `"aws:SecureTransport":"true"`)
	require.True(t, h.Options().Equivalent("Policy", policy, got["Policy"]))
}
