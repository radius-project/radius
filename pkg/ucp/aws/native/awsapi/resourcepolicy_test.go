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

package awsapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// requireRejected requires err to be a rejected client failure with message.
func requireRejected(t *testing.T, err error, message string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.Failure{Message: message, ClientError: true, Outcome: native.OutcomeRejected}, *failure)
}

func Test_TemplatePolicy(t *testing.T) {
	policy, err := TemplatePolicy("AWS::X::Policy", map[string]any{"Policy": `{"Version":"2012-10-17"}`})
	require.NoError(t, err)
	require.Equal(t, `{"Version":"2012-10-17"}`, policy)

	_, err = TemplatePolicy("AWS::X::Policy", map[string]any{"Policy": ""})
	requireRejected(t, err, "Policy can't be empty: set the policy as JSON")
	for _, properties := range []map[string]any{{}, {"Policy": map[string]any{"Version": "2012-10-17"}}} {
		_, err = TemplatePolicy("AWS::X::Policy", properties)
		requireRejected(t, err, "Policy of an AWS::X::Policy must be set to the policy as JSON")
	}
}

func Test_ConfirmPolicy(t *testing.T) {
	const sent = `{"Statement":[{"Effect":"Allow","Principal":{"AWS":"123456789012"},"Action":"x:Get","Resource":"arn:aws:x:us-west-2:123456789012:thing/a"}]}`
	const stored = `{"Version":"2008-10-17","Statement":{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::123456789012:root"},"Action":"x:Get","Resource":"arn:aws:x:us-west-2:123456789012:thing/a"}}`
	noWait := func(context.Context, time.Duration) {}

	t.Run("stops once a read shows the policy in AWS's form", func(t *testing.T) {
		answers := []map[string]any{{"Policy": `{"Statement":[]}`}, {"Policy": stored}}
		reads := 0
		waits := []time.Duration{}
		err := ConfirmPolicy(t.Context(), func(_ context.Context, d time.Duration) { waits = append(waits, d) }, "the policy", sent, "2008-10-17",
			func(context.Context) (map[string]any, error) {
				reads++
				return answers[reads-1], nil
			})
		require.NoError(t, err)
		require.Equal(t, 2, reads)
		require.Equal(t, []time.Duration{time.Second}, waits)
	})

	t.Run("fails with an unknown outcome when no read shows it", func(t *testing.T) {
		reads := 0
		err := ConfirmPolicy(t.Context(), noWait, `the policy of "a"`, sent, "", func(context.Context) (map[string]any, error) {
			reads++
			return map[string]any{"Policy": stored}, nil
		})
		require.Equal(t, 20, reads, "a stored Version doesn't match a policy without one when the service has no default")
		requireUnconfirmed(t, err, false, `AWS accepted the change to the policy of "a", but no read showed it within 20s`)
	})
}

func Test_PolicyProgress(t *testing.T) {
	read := func(err error) func(context.Context) (map[string]any, error) {
		return func(context.Context) (map[string]any, error) { return map[string]any{"Policy": "{}"}, err }
	}
	down := errors.New("read down")

	progress, err := PolicyProgress(t.Context(), native.OperationCreate, read(nil))
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true}, progress)
	_, err = PolicyProgress(t.Context(), native.OperationCreate, read(native.ErrNotFound))
	require.ErrorIs(t, err, native.ErrNotFound, "a create waits until a read finds the policy")

	progress, err = PolicyProgress(t.Context(), native.OperationDelete, read(nil))
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "present", Waiting: "absent"}, progress)
	_, err = PolicyProgress(t.Context(), native.OperationDelete, read(down))
	require.ErrorIs(t, err, down)

	progress, err = PolicyProgress(t.Context(), native.OperationUpdate, read(down))
	require.NoError(t, err, "an update doesn't read")
	require.Equal(t, native.Progress{Done: true}, progress)
}

func Test_InvalidID(t *testing.T) {
	requireRejected(t, InvalidID("AWS::X::Policy", "ResourceArn", "arn:aws:s3:::bucket", "the ARN of a thing"),
		`ResourceArn "arn:aws:s3:::bucket" of an AWS::X::Policy must be the ARN of a thing`)
}

func Test_ARNInRegion(t *testing.T) {
	require.NoError(t, ARNInRegion("AWS::X::Policy", "ResourceArn", "arn:aws:x:us-west-2:123456789012:thing/a", "us-west-2"))
	requireRejected(t, ARNInRegion("AWS::X::Policy", "ResourceArn", "thing/a", "us-west-2"), `ResourceArn "thing/a" of an AWS::X::Policy must be an ARN`)
	requireRejected(t, ARNInRegion("AWS::X::Policy", "ResourceArn", "arn:aws:x:us-east-1:123456789012:thing/a", "us-west-2"),
		`ResourceArn "arn:aws:x:us-east-1:123456789012:thing/a" of an AWS::X::Policy names a resource in us-east-1, but the deployment is in us-west-2`)
}

func Test_PolicyMadeByCreate(t *testing.T) {
	const put = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"111122223333"},"Action":"x:Get","Resource":"*"}]}`
	properties := map[string]any{"ResourceArn": "arn:aws:x:us-west-2:111122223333:thing/a", "Policy": put}
	read := func(policy string, err error) func(context.Context) (map[string]any, error) {
		return func(context.Context) (map[string]any, error) { return map[string]any{"Policy": policy}, err }
	}
	made, err := PolicyMadeByCreate(t.Context(), properties, "", read(`{"Statement":[{"Resource":"*","Action":["x:Get"],"Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Effect":"Allow"}],"Version":"2012-10-17"}`, nil))
	require.NoError(t, err)
	require.True(t, made, "the policy AWS stores in another form is the create's")

	made, err = PolicyMadeByCreate(t.Context(), properties, "", read(strings.Replace(put, "x:Get", "x:Delete", 1), nil))
	require.NoError(t, err)
	require.False(t, made, "another writer's policy isn't the create's")

	_, err = PolicyMadeByCreate(t.Context(), properties, "", read("", native.ErrNotFound))
	require.ErrorIs(t, err, native.ErrNotFound)
}
