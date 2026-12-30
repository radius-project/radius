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
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/arn"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

const (
	// policyConfirmReads is how many times ConfirmPolicy reads before it stops waiting for a read to show a policy,
	// and policyConfirmPause how long it waits between reads.
	policyConfirmReads = 20
	policyConfirmPause = time.Second
)

// TemplatePolicy returns the Policy of properties, a template of typeName, such as AWS::CodeBuild::ResourcePolicy. A
// template that sets it to "" (see Empty), leaves it out, or sets it to a value that isn't a string is rejected.
func TemplatePolicy(typeName string, properties map[string]any) (string, error) {
	if SetsEmpty(properties, "Policy") {
		return "", Empty("Policy", "set the policy as JSON")
	}
	policy := String(properties, "Policy")
	if policy == "" {
		return "", Invalid(typeName, "Policy", "set to the policy as JSON")
	}
	return policy, nil
}

// ConfirmPolicy waits until read shows policy, which a put just sent, as Confirm does. A read shows it when its Policy
// means the same, as SamePolicy says with defaultVersion. what names the policy, such as `the policy of "arn:..."`.
func ConfirmPolicy(ctx context.Context, wait Pause, what string, policy string, defaultVersion string, read func(context.Context) (map[string]any, error)) error {
	return Confirm(ctx, wait, policyConfirmReads, policyConfirmPause, what, read, func(got map[string]any) bool {
		return SamePolicy(policy, String(got, "Policy"), defaultVersion)
	})
}

// PolicyMadeByCreate is MadeByCreate (native.CreateChecker) of a resource policy whose create puts the template's
// policy: AWS has the create's policy when read shows one that means the same as properties' Policy, as SamePolicy says
// with defaultVersion. A put replaces any policy, so another writer's policy, put before or after a create whose answer
// UCP lost, is the create's only when it means the same.
func PolicyMadeByCreate(ctx context.Context, properties map[string]any, defaultVersion string, read func(context.Context) (map[string]any, error)) (bool, error) {
	got, err := read(ctx)
	if err != nil {
		return false, err
	}
	return SamePolicy(String(properties, "Policy"), String(got, "Policy"), defaultVersion), nil
}

// PolicyProgress is the Progress of a resource policy whose create and update put the policy and wait, with
// ConfirmPolicy, until a read shows it. A create is done once read finds the policy, reading once, so UCP reads again
// while AWS may not show a new one yet (native.Options.CreateVisibility). An update is done, because it waited, and a
// delete is done, with ErrNotFound, once read no longer finds the policy.
func PolicyProgress(ctx context.Context, op native.Operation, read func(context.Context) (map[string]any, error)) (native.Progress, error) {
	switch op {
	case native.OperationCreate:
		if _, err := read(ctx); err != nil {
			return native.Progress{}, err
		}
		return native.Progress{Done: true}, nil
	case native.OperationDelete:
		if _, err := read(ctx); err != nil {
			return native.Progress{}, err
		}
		return native.Progress{State: "present", Waiting: "absent"}, nil
	}
	return native.Progress{Done: true}, nil
}

// ARNInRegion returns a rejected client failure unless value, the property name of a template of typeName, is the ARN
// of a resource in region. A handler checks it before a call about a resource in another region, which some services
// answer as if the resource were missing, or with an error that looks like AWS may have applied the call.
func ARNInRegion(typeName string, name string, value string, region string) error {
	parsed, err := arn.Parse(value)
	if err != nil {
		return InvalidID(typeName, name, value, "an ARN")
	}
	if parsed.Region != region {
		return &native.Failure{
			Message:     fmt.Sprintf("%s %q of an %s names a resource in %s, but the deployment is in %s", name, value, typeName, parsed.Region, region),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return nil
}
