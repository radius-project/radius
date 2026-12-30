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
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sesVersion is the Version SES gives a policy that has none.
const sesVersion = "2008-10-17"

func Test_SamePolicy(t *testing.T) {
	const base = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Action":"ses:SendEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`
	cases := []struct {
		name  string
		other string
		same  bool
	}{
		{"the same", base, true},
		{"whitespace and key order", `{ "Statement": [ { "Resource": "arn:aws:ses:us-west-2:111122223333:identity/a@example.com", "Action": "ses:SendEmail",
			"Principal": { "AWS": "arn:aws:iam::111122223333:root" }, "Effect": "Allow" } ], "Version": "2012-10-17" }`, true},
		{"a list of one value", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::111122223333:root"]},"Action":["ses:SendEmail"],"Resource":["arn:aws:ses:us-west-2:111122223333:identity/a@example.com"]}]}`, true},
		{"an account ID for its root ARN", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"111122223333"},"Action":"ses:SendEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`, true},
		{"a duplicate list value", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Action":["ses:SendEmail","ses:SendEmail"],"Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`, true},
		{"another action", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Action":"ses:SendRawEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`, false},
		{"another account", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"444455556666"},"Action":"ses:SendEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`, false},
		{"a user of the account for its root", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:user/u"},"Action":"ses:SendEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`, false},
		{"no Version for 2012-10-17", `{"Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Action":"ses:SendEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`, false},
		{"another effect", `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Action":"ses:SendEmail","Resource":"arn:aws:ses:us-west-2:111122223333:identity/a@example.com"}]}`, false},
		{"not JSON", `not json`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.same, SamePolicy(base, c.other, sesVersion))
			require.Equal(t, c.same, SamePolicy(c.other, base, sesVersion))
		})
	}

	t.Run("a root ARN in another partition", func(t *testing.T) {
		// SES rejects a principal in another partition, so the template's policy must be sent, not counted as the
		// one SES has.
		for _, partition := range []string{"aws-cn", "aws-us-gov"} {
			other := strings.Replace(base, "arn:aws:iam::", "arn:"+partition+":iam::", 1)
			require.False(t, SamePolicy(other, base, sesVersion), partition)
		}
	})
	t.Run("an account ID for the root ARN of the identity's partition", func(t *testing.T) {
		stored := strings.ReplaceAll(base, "arn:aws:", "arn:aws-cn:")
		template := strings.Replace(stored, "arn:aws-cn:iam::111122223333:root", "111122223333", 1)
		require.True(t, SamePolicy(template, stored, sesVersion))
		otherRoot := strings.Replace(stored, "arn:aws-cn:iam::", "arn:aws:iam::", 1)
		require.False(t, SamePolicy(template, otherRoot, sesVersion), "an account ID is the root ARN of the identity's partition")
	})
	t.Run("no Version for the service's default", func(t *testing.T) {
		require.True(t, SamePolicy(`{"Statement":[]}`, `{"Version":"2008-10-17","Statement":[]}`, sesVersion))
		require.True(t, SamePolicy(`{"Statement":[]}`, `{"Version":"2012-10-17","Statement":[]}`, "2012-10-17"))
		require.False(t, SamePolicy(`{"Statement":[]}`, `{"Version":"2012-10-17","Statement":[]}`, sesVersion))
		require.False(t, SamePolicy(`{"Statement":[]}`, `{"Version":"2012-10-17","Statement":[]}`, ""), "with no default, a missing Version is not any Version")
		require.True(t, SamePolicy(`{"Statement":[]}`, `{"Statement":[]}`, ""))
	})
	t.Run("lists in any order, and a statement that isn't a list", func(t *testing.T) {
		require.True(t, SamePolicy(
			`{"Statement":{"Effect":"Allow","Action":["ses:SendEmail","ses:SendRawEmail"],"Resource":"arn:aws-cn:ses:cn-north-1:111122223333:identity/a","Principal":{"AWS":["111122223333","444455556666"]},"Condition":{"NumericLessThan":{"x":1}}}}`,
			`{"Statement":[{"Effect":"Allow","Action":["ses:SendRawEmail","ses:SendEmail"],"Resource":"arn:aws-cn:ses:cn-north-1:111122223333:identity/a","Principal":{"AWS":["arn:aws-cn:iam::444455556666:root","arn:aws-cn:iam::111122223333:root"]},"Condition":{"NumericLessThan":{"x":1}}}]}`,
			sesVersion))
		require.False(t, SamePolicy(`{"Statement":[{"Condition":{"NumericLessThan":{"x":1}}}]}`, `{"Statement":[{"Condition":{"NumericLessThan":{"x":2}}}]}`, sesVersion))
	})
	t.Run("a policy whose only resource is * is in the aws partition", func(t *testing.T) {
		require.True(t, SamePolicy(
			`{"Statement":[{"Principal":{"AWS":"111122223333"},"Resource":"*"}]}`,
			`{"Statement":[{"Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Resource":"*"}]}`, ""))
	})
	t.Run("an account ID outside a principal is not its root ARN", func(t *testing.T) {
		require.False(t, SamePolicy(
			`{"Statement":[{"Condition":{"StringEquals":{"aws:SourceAccount":"111122223333"}}}]}`,
			`{"Statement":[{"Condition":{"StringEquals":{"aws:SourceAccount":"arn:aws:iam::111122223333:root"}}}]}`,
			sesVersion,
		))
	})
}

func Test_PolicyEquivalent(t *testing.T) {
	equivalent := PolicyEquivalent("Policy", sesVersion)
	require.True(t, equivalent("Policy", `{"Statement":[]}`, `{"Version":"2008-10-17","Statement":[]}`), "SamePolicy decides, with the default Version")
	require.False(t, equivalent("Policy", `{"Statement":[]}`, `{"Version":"2012-10-17","Statement":[]}`))
	require.False(t, equivalent("PolicyName", `{"Statement":[]}`, `{"Statement":[]}`), "only the policy property")
	require.False(t, equivalent("Policy", map[string]any{}, `{}`), "only strings")
	require.False(t, equivalent("Policy", `{}`, nil))
}

// Test_SamePolicy_ConditionScalars checks a Condition whose values are JSON booleans and numbers, which services
// store as strings: each matches the same policy with the values quoted, in either order, and not other values.
// Test_SamePolicy_LargeIntegers checks that two integers float64 can't tell apart stay different, unquoted or not.
func Test_SamePolicy_LargeIntegers(t *testing.T) {
	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"*","Condition":{"NumericEquals":{"aws:EpochTime":%s}}}]}`
	require.False(t, SamePolicy(fmt.Sprintf(policy, "12345678901234567890"), fmt.Sprintf(policy, "12345678901234567891"), ""))
	require.False(t, SamePolicy(fmt.Sprintf(policy, "12345678901234567890"), fmt.Sprintf(policy, `"12345678901234567891"`), ""))
	require.True(t, SamePolicy(fmt.Sprintf(policy, "12345678901234567890"), fmt.Sprintf(policy, `"12345678901234567890"`), ""))
	require.False(t, SamePolicy(fmt.Sprintf(policy, "1")+" {}", fmt.Sprintf(policy, "1"), ""), "text after the object isn't a policy")
}

func Test_SamePolicy_ConditionScalars(t *testing.T) {
	const base = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"111122223333"},"Action":"codebuild:BatchGetReports","Resource":"arn:aws:codebuild:us-west-2:111122223333:report-group/r","Condition":%s}]}`
	for _, c := range []struct{ name, unquoted, stored, other string }{
		{"a boolean", `{"Bool":{"aws:SecureTransport":true}}`, `{"Bool":{"aws:SecureTransport":"true"}}`, `{"Bool":{"aws:SecureTransport":"false"}}`},
		{"a number", `{"NumericLessThan":{"aws:MultiFactorAuthAge":3600}}`, `{"NumericLessThan":{"aws:MultiFactorAuthAge":"3600"}}`, `{"NumericLessThan":{"aws:MultiFactorAuthAge":"360"}}`},
		{"a large number", `{"NumericLessThan":{"aws:EpochTime":1700000000}}`, `{"NumericLessThan":{"aws:EpochTime":"1700000000"}}`, `{"NumericLessThan":{"aws:EpochTime":"1.7e+09"}}`},
		{"a list of numbers", `{"NumericEquals":{"s3:max-keys":[10,20]}}`, `{"NumericEquals":{"s3:max-keys":["20","10"]}}`, `{"NumericEquals":{"s3:max-keys":["10"]}}`},
		// float64 holds both of these as 9007199254740992, so they would compare equal.
		{"an integer past float64's precision", `{"NumericEquals":{"aws:EpochTime":9007199254740993}}`, `{"NumericEquals":{"aws:EpochTime":"9007199254740993"}}`, `{"NumericEquals":{"aws:EpochTime":9007199254740992}}`},
		{"a number in exponent form", `{"NumericLessThan":{"aws:MultiFactorAuthAge":3.6e3}}`, `{"NumericLessThan":{"aws:MultiFactorAuthAge":"3600"}}`, `{"NumericLessThan":{"aws:MultiFactorAuthAge":"3601"}}`},
		{"a decimal", `{"NumericLessThan":{"aws:MultiFactorAuthAge":0.50}}`, `{"NumericLessThan":{"aws:MultiFactorAuthAge":"0.5"}}`, `{"NumericLessThan":{"aws:MultiFactorAuthAge":"0.51"}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			unquoted, stored, other := fmt.Sprintf(base, c.unquoted), fmt.Sprintf(base, c.stored), fmt.Sprintf(base, c.other)
			require.True(t, SamePolicy(unquoted, stored, "2008-10-17"))
			require.True(t, SamePolicy(stored, unquoted, "2008-10-17"))
			require.False(t, SamePolicy(unquoted, other, "2008-10-17"))
		})
	}
}

func Test_NumberString(t *testing.T) {
	for in, want := range map[string]string{"1e3": "1000", "-0": "0", "0.50": "0.5", "12345678901234567890": "12345678901234567890", "not a number": "not a number"} {
		require.Equal(t, want, numberString(json.Number(in)), in)
	}
}
