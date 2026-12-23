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

package globalaccelerator

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// missingListener is a listener AWS doesn't have.
const missingListener = testAcceleratorArn + "/listener/ffffffff"

// createRanges returns a call that creates a listener of the accelerator with the port ranges, each a pair of ports.
func createRanges(acceleratorArn string, token string, ports ...int32) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.CreateCustomRoutingListener(ctx, &globalaccelerator.CreateCustomRoutingListenerInput{
			AcceleratorArn: aws.String(acceleratorArn), IdempotencyToken: aws.String(token), PortRanges: pairs(ports),
		})
		return err
	}
}

// pairs returns ports, in pairs, as port ranges.
func pairs(ports []int32) []types.PortRange {
	out := []types.PortRange{}
	for i := 0; i+1 < len(ports); i += 2 {
		out = append(out, types.PortRange{FromPort: aws.Int32(ports[i]), ToPort: aws.Int32(ports[i+1])})
	}
	return out
}

// updateListener returns a call that sets the listener's port ranges, each a pair of ports.
func updateListener(arn string, ports ...int32) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.UpdateCustomRoutingListener(ctx, &globalaccelerator.UpdateCustomRoutingListenerInput{ListenerArn: aws.String(arn), PortRanges: pairs(ports)})
		return err
	}
}

// describeListener returns a call that reads the listener, and fails unless it has the port ranges, each a pair.
func describeListener(arn string, ports ...int32) call {
	return func(ctx context.Context, f *fake) error {
		out, err := f.DescribeCustomRoutingListener(ctx, &globalaccelerator.DescribeCustomRoutingListenerInput{ListenerArn: aws.String(arn)})
		if err != nil {
			return err
		}
		if got, want := fmt.Sprint(listenerRanges(out.Listener)), fmt.Sprint(sortRanges(listenerRanges(&types.CustomRoutingListener{PortRanges: pairs(ports)}))); got != want {
			return fmt.Errorf("the listener has %s, not %s", got, want)
		}
		return nil
	}
}

// deleteListener returns a call that deletes the listener.
func deleteListener(arn string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.DeleteCustomRoutingListener(ctx, &globalaccelerator.DeleteCustomRoutingListenerInput{ListenerArn: aws.String(arn)})
		return err
	}
}

// listenerAPI records the Global Accelerator calls CustomRoutingListener makes.
var listenerAPI = map[string]nativetest.Call{
	"CreateCustomRoutingListener": {
		Doc: reference + "API_CreateCustomRoutingListener.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(createRanges(missingAccelerator, "t", 7000, 7000)), Code: codeAcceleratorNotFound},
			{Rule: "a listener has at most 10 port ranges", Break: against(createRanges(testAcceleratorArn, "t", 1, 1, 3, 3, 5, 5, 7, 7, 9, 9, 11, 11, 13, 13, 15, 15, 17, 17, 19, 19, 21, 21)), Code: codeLimitExceeded},
			{Rule: "a port is from 1 to 65535", Break: against(createRanges(testAcceleratorArn, "t", 65000, 65536)), Code: codeInvalid, Doc: reference + "API_PortRange.html"},
			{Rule: "FromPort is no higher than ToPort", Break: against(createRanges(testAcceleratorArn, "t", 7001, 7000)), Code: codeInvalidPortRange},
			{Rule: "the ranges don't overlap the ranges of the accelerator's other listeners", Break: against(createRanges(testAcceleratorArn, "t", 5500, 6500)), Code: codeInvalidPortRange},
			{
				Rule: "the same idempotency token with the same values returns the first listener, and with other values makes another",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					var a, b, c string
					if err := against(createListener(testAcceleratorArn, "t", &a, 7000, 7010), createListener(testAcceleratorArn, "t", &b, 7000, 7010), createListener(testAcceleratorArn, "t", &c, 8000, 8010))(ctx, store); err != nil {
						return err
					}
					if a != b || a == c {
						return fmt.Errorf("the creates made %s, %s, and %s", a, b, c)
					}
					return nil
				},
			},
			{Rule: "a new listener makes the accelerator IN_PROGRESS", Check: against(createRanges(testAcceleratorArn, "t", 7000, 7000), status(testAcceleratorArn, types.CustomRoutingAcceleratorStatusInProgress))},
		},
		Unclear: errorsUnclear + " The page doesn't say that a listener can't overlap another listener of the accelerator, that a " +
			"token sent again with other values makes another listener, or that AWS took ranges of one listener that overlap " +
			"each other; all three happened in runs, and the fake does the same. AWS answered 11 port ranges with " +
			"LimitExceededException, which the SDK retries as a throttle.",
	},
	"DescribeCustomRoutingListener": {
		Doc: reference + "API_DescribeCustomRoutingListener.html",
		Rules: []nativetest.Rule{
			{Rule: "the listener exists", Break: against(describeListener(missingListener)), Code: codeListenerNotFound},
			{Rule: "AWS reports the listener's port ranges", Check: against(describeListener(testListenerArn, 5000, 5999))},
		},
		Unclear: errorsUnclear,
	},
	"UpdateCustomRoutingListener": {
		Doc: reference + "API_UpdateCustomRoutingListener.html",
		Rules: []nativetest.Rule{
			{Rule: "the listener exists", Break: against(updateListener(missingListener, 5000, 5999)), Code: codeListenerNotFound},
			{Rule: "the port ranges only widen", Break: against(updateListener(testListenerArn, 5000, 5500)), Code: codeInvalidPortRange},
			{Rule: "the ranges don't overlap the ranges of the accelerator's other listeners", Break: against(createRanges(testAcceleratorArn, "t", 7000, 7000), updateListener(testListenerArn, 5000, 7000)), Code: codeInvalidPortRange},
			{Rule: "a listener has at most 10 port ranges", Break: against(updateListener(testListenerArn, 5000, 5999, 1, 1, 3, 3, 7, 7, 9, 9, 11, 11, 13, 13, 15, 15, 17, 17, 19, 19, 21, 21)), Code: codeLimitExceeded},
			{
				Rule:  "wider ranges replace the listener's, and the accelerator is IN_PROGRESS",
				Check: against(updateListener(testListenerArn, 5000, 5999, 7000, 7010), describeListener(testListenerArn, 5000, 5999, 7000, 7010), status(testAcceleratorArn, types.CustomRoutingAcceleratorStatusInProgress)),
			},
			{Rule: "ranges split differently that keep every port are a widening", Check: against(updateListener(testListenerArn, 5000, 5499, 5500, 6000))},
		},
		Unclear: errorsUnclear + " The page says a call fails when it removes ports a subnet endpoint uses, but AWS refused any " +
			"narrower ranges in runs, with InvalidPortRangeException, even for a listener without endpoint groups. It doesn't " +
			"say whether ranges split differently that keep every port count as narrower; the fake takes them.",
	},
	"DeleteCustomRoutingListener": {
		Doc: reference + "API_DeleteCustomRoutingListener.html",
		Rules: []nativetest.Rule{
			{Rule: "the listener exists", Break: against(deleteListener(missingListener)), Code: codeListenerNotFound},
			{Rule: "the listener has no endpoint groups", Break: against(createGroup(testListenerArn, "t", "us-west-2", nil), deleteListener(testListenerArn)), Code: codeEndpointGroupFound},
			{
				Rule: "a deleted listener is gone at once",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					err := against(deleteListener(testListenerArn), describeListener(testListenerArn))(ctx, store)
					if !awsapi.HasCode(err, codeListenerNotFound) {
						return fmt.Errorf("AWS still has the deleted listener: %v", err)
					}
					return nil
				},
			},
		},
		Unclear: errorsUnclear + " The page doesn't say how soon the listener is gone; it was at once in runs.",
	},
	"ListCustomRoutingListeners":       listListenersCall,
	"ListCustomRoutingEndpointGroups":  listGroupsCall,
	"DescribeCustomRoutingAccelerator": describeAcceleratorCall,
}
