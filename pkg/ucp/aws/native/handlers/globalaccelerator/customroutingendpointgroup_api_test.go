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
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// missingGroup is an endpoint group AWS doesn't have.
const missingGroup = testListenerArn + "/endpoint-group/ffffffffffff"

// tcp is a destination configuration of the ports, for TCP.
func tcp(from int32, to int32) types.CustomRoutingDestinationConfiguration {
	return types.CustomRoutingDestinationConfiguration{FromPort: aws.Int32(from), ToPort: aws.Int32(to), Protocols: []types.CustomRoutingProtocol{types.CustomRoutingProtocolTcp}}
}

// createGroup returns a call that creates an endpoint group of the listener in the region with the destination
// configurations, or port 80 for TCP when there are none, and saves its ARN in arn when arn isn't nil.
func createGroup(listenerArn string, token string, region string, arn *string, destinations ...types.CustomRoutingDestinationConfiguration) call {
	return func(ctx context.Context, f *fake) error {
		if len(destinations) == 0 {
			destinations = []types.CustomRoutingDestinationConfiguration{tcp(80, 80)}
		}
		out, err := f.CreateCustomRoutingEndpointGroup(ctx, &globalaccelerator.CreateCustomRoutingEndpointGroupInput{
			ListenerArn: aws.String(listenerArn), EndpointGroupRegion: aws.String(region), IdempotencyToken: aws.String(token), DestinationConfigurations: destinations,
		})
		if err == nil && arn != nil {
			*arn = aws.ToString(out.EndpointGroup.EndpointGroupArn)
		}
		return err
	}
}

// withGroup returns calls made after creating an endpoint group of the seed's listener in us-west-2 for TCP port 80,
// given its ARN.
func withGroup(calls ...func(arn string) call) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		var arn string
		all := []call{createGroup(testListenerArn, "t", "us-west-2", &arn)}
		for _, c := range calls {
			all = append(all, func(ctx context.Context, f *fake) error { return c(arn)(ctx, f) })
		}
		return against(all...)(ctx, store)
	}
}

// addEndpoints returns a call that adds the subnets to the group.
func addEndpoints(subnets ...string) func(arn string) call {
	return func(arn string) call {
		return func(ctx context.Context, f *fake) error {
			configurations := []types.CustomRoutingEndpointConfiguration{}
			for _, s := range subnets {
				configurations = append(configurations, types.CustomRoutingEndpointConfiguration{EndpointId: aws.String(s)})
			}
			_, err := f.AddCustomRoutingEndpoints(ctx, &globalaccelerator.AddCustomRoutingEndpointsInput{EndpointGroupArn: aws.String(arn), EndpointConfigurations: configurations})
			return err
		}
	}
}

// removeEndpoints returns a call that removes the subnets from the group.
func removeEndpoints(subnets ...string) func(arn string) call {
	return func(arn string) call {
		return func(ctx context.Context, f *fake) error {
			_, err := f.RemoveCustomRoutingEndpoints(ctx, &globalaccelerator.RemoveCustomRoutingEndpointsInput{EndpointGroupArn: aws.String(arn), EndpointIds: subnets})
			return err
		}
	}
}

// endpointsAre returns a call that reads the group, and fails unless it has the subnets.
func endpointsAre(subnets ...string) func(arn string) call {
	return func(arn string) call {
		return func(ctx context.Context, f *fake) error {
			out, err := f.DescribeCustomRoutingEndpointGroup(ctx, &globalaccelerator.DescribeCustomRoutingEndpointGroupInput{EndpointGroupArn: aws.String(arn)})
			if err != nil {
				return err
			}
			got := groupEndpoints(out.EndpointGroup)
			slices.Sort(subnets)
			if !slices.Equal(got, subnets) {
				return fmt.Errorf("the group has %v, not %v", got, subnets)
			}
			return nil
		}
	}
}

// deleteGroup returns a call that deletes the group.
func deleteGroup(arn string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.DeleteCustomRoutingEndpointGroup(ctx, &globalaccelerator.DeleteCustomRoutingEndpointGroupInput{EndpointGroupArn: aws.String(arn)})
		return err
	}
}

// listGroups returns a call that lists the listener's endpoint groups.
func listGroups(listenerArn string, maxResults *int32, nextToken *string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.ListCustomRoutingEndpointGroups(ctx, &globalaccelerator.ListCustomRoutingEndpointGroupsInput{ListenerArn: aws.String(listenerArn), MaxResults: maxResults, NextToken: nextToken})
		return err
	}
}

var listGroupsCall = nativetest.Call{
	Doc: reference + "API_ListCustomRoutingEndpointGroups.html",
	Rules: []nativetest.Rule{
		{Rule: "the listener exists", Break: against(listGroups(missingListener, nil, nil)), Code: codeListenerNotFound},
		{Rule: "MaxResults is from 1 to 100", Break: against(listGroups(testListenerArn, aws.Int32(0), nil)), Code: codeInvalid},
		{Rule: "NextToken is one AWS returned", Break: against(listGroups(testListenerArn, nil, aws.String("x"))), Code: codeInvalidNextToken},
		{
			Rule: "a call with NextToken lists the next page",
			Check: against(createGroup(testListenerArn, "a", "us-west-2", nil), createGroup(testListenerArn, "b", "us-east-1", nil), func(ctx context.Context, f *fake) error {
				first, err := f.ListCustomRoutingEndpointGroups(ctx, &globalaccelerator.ListCustomRoutingEndpointGroupsInput{ListenerArn: aws.String(testListenerArn), MaxResults: aws.Int32(1)})
				if err != nil {
					return err
				}
				next, err := f.ListCustomRoutingEndpointGroups(ctx, &globalaccelerator.ListCustomRoutingEndpointGroupsInput{ListenerArn: aws.String(testListenerArn), MaxResults: aws.Int32(1), NextToken: first.NextToken})
				if err != nil {
					return err
				}
				if n := len(first.EndpointGroups) + len(next.EndpointGroups); n != 2 || next.NextToken != nil {
					return fmt.Errorf("AWS lists %d endpoint groups across the pages, not 2", n)
				}
				return nil
			}),
		},
	},
	Unclear: errorsUnclear + " The page doesn't name the error of a MaxResults out of range; the fake answers InvalidArgumentException.",
}

// endpointGroupAPI records the Global Accelerator calls CustomRoutingEndpointGroup makes.
var endpointGroupAPI = map[string]nativetest.Call{
	"CreateCustomRoutingEndpointGroup": {
		Doc: reference + "API_CreateCustomRoutingEndpointGroup.html",
		Rules: []nativetest.Rule{
			{Rule: "the listener exists", Break: against(createGroup(missingListener, "t", "us-west-2", nil)), Code: codeListenerNotFound},
			{Rule: "the Region is one AWS has", Break: against(createGroup(testListenerArn, "t", "us-nowhere-1", nil)), Code: codeInvalid},
			{Rule: "a listener has at most one endpoint group in a Region", Break: against(createGroup(testListenerArn, "a", "us-west-2", nil), createGroup(testListenerArn, "b", "us-west-2", nil)), Code: codeGroupExists},
			{Rule: "a port is from 1 to 65535", Break: against(createGroup(testListenerArn, "t", "us-west-2", nil, tcp(65535, 65536))), Code: codeInvalid, Doc: reference + "API_CustomRoutingDestinationConfiguration.html"},
			{Rule: "FromPort is no higher than ToPort", Break: against(createGroup(testListenerArn, "t", "us-west-2", nil, tcp(81, 80))), Code: codeInvalid},
			{Rule: "the destination port ranges don't overlap", Break: against(createGroup(testListenerArn, "t", "us-west-2", nil, tcp(80, 90), tcp(85, 95))), Code: codeInvalid},
			{
				Rule: "the protocols are TCP, UDP, or both, each once",
				Doc:  reference + "API_CustomRoutingDestinationConfiguration.html",
				Break: against(createGroup(testListenerArn, "t", "us-west-2", nil, types.CustomRoutingDestinationConfiguration{
					FromPort: aws.Int32(80), ToPort: aws.Int32(80), Protocols: []types.CustomRoutingProtocol{types.CustomRoutingProtocolTcp, types.CustomRoutingProtocolTcp},
				})),
				Code: codeInvalid,
			},
			{
				Rule: "the same idempotency token with the same values returns the first group, and with other values tries another",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					var a, b, c string
					if err := against(createGroup(testListenerArn, "t", "us-west-2", &a), createGroup(testListenerArn, "t", "us-west-2", &b), createGroup(testListenerArn, "t", "us-east-1", &c))(ctx, store); err != nil {
						return err
					}
					if a != b || a == c {
						return fmt.Errorf("the creates made %s, %s, and %s", a, b, c)
					}
					return nil
				},
			},
			{Rule: "a new group has no endpoints, and makes the accelerator IN_PROGRESS", Check: withGroup(endpointsAre(), func(string) call { return status(testAcceleratorArn, types.CustomRoutingAcceleratorStatusInProgress) })},
		},
		Unclear: errorsUnclear + " The page doesn't give the rules of the destination ports; AWS answered each break above with " +
			"InvalidArgumentException in runs. It doesn't say that a token sent again with other values is a new create, as it " +
			"was for accelerators and listeners in runs, and the fake does the same.",
	},
	"DescribeCustomRoutingEndpointGroup": {
		Doc: reference + "API_DescribeCustomRoutingEndpointGroup.html",
		Rules: []nativetest.Rule{
			{Rule: "the endpoint group exists", Break: against(func(ctx context.Context, f *fake) error { return endpointsAre()(missingGroup)(ctx, f) }), Code: codeEndpointGroupNotFound},
		},
		Unclear: errorsUnclear + " The page doesn't say that AWS reports which destinations take traffic; it doesn't.",
	},
	"DeleteCustomRoutingEndpointGroup": {
		Doc: reference + "API_DeleteCustomRoutingEndpointGroup.html",
		Rules: []nativetest.Rule{
			{Rule: "the endpoint group exists", Break: against(deleteGroup(missingGroup)), Code: codeEndpointGroupNotFound},
			{
				Rule: "a group with endpoints is deleted with them, and is gone at once",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					err := withGroup(addEndpoints(testSubnet), func(arn string) call { return deleteGroup(arn) }, endpointsAre())(ctx, store)
					if !awsapi.HasCode(err, codeEndpointGroupNotFound) {
						return fmt.Errorf("AWS still has the deleted group: %v", err)
					}
					return nil
				},
			},
		},
		Unclear: errorsUnclear + " The page doesn't say whether a group with endpoints can be deleted; it was, at once, in a run.",
	},
	"AddCustomRoutingEndpoints": {
		Doc: reference + "API_AddCustomRoutingEndpoints.html",
		Rules: []nativetest.Rule{
			{Rule: "the endpoint group exists", Break: against(func(ctx context.Context, f *fake) error { return addEndpoints(testSubnet)(missingGroup)(ctx, f) }), Code: codeEndpointGroupNotFound},
			{Rule: "a call adds 1 to 20 endpoints", Break: withGroup(addEndpoints()), Code: codeInvalid},
			{Rule: "an endpoint is added once", Break: withGroup(addEndpoints(testSubnet), addEndpoints(testSubnet)), Code: codeEndpointExists},
			{Rule: "the subnet's VPC has an internet gateway", Break: withGroup(addEndpoints(testNoGatewaySubnet)), Code: codeInvalid},
			{
				Rule: "the listener has a port for each address of the subnet and destination port",
				Break: against(func(ctx context.Context, f *fake) error {
					var arn string
					if err := createGroup(testListenerArn, "t", "us-west-2", &arn, tcp(1000, 1100))(ctx, f); err != nil {
						return err
					}
					return addEndpoints(testSubnet)(arn)(ctx, f)
				}),
				Code: codeLimitExceeded,
			},
			{Rule: "the group lists the endpoints added, and the accelerator is IN_PROGRESS", Check: withGroup(addEndpoints(testSubnet, testOtherSubnet), endpointsAre(testSubnet, testOtherSubnet))},
		},
		Unclear: errorsUnclear + " The page doesn't say what AWS answers for a subnet whose VPC has no internet gateway; it answered " +
			"InvalidArgumentException in a run. The fake gives each subnet 16 addresses.",
	},
	"RemoveCustomRoutingEndpoints": {
		Doc: reference + "API_RemoveCustomRoutingEndpoints.html",
		Rules: []nativetest.Rule{
			{Rule: "the endpoint group exists", Break: against(func(ctx context.Context, f *fake) error { return removeEndpoints(testSubnet)(missingGroup)(ctx, f) }), Code: codeEndpointGroupNotFound},
			{Rule: "EndpointIds isn't empty", Break: withGroup(removeEndpoints()), Code: codeInvalid},
			{Rule: "the group has the endpoint", Break: withGroup(removeEndpoints(testSubnet)), Code: codeEndpointNotFound},
			{Rule: "the group no longer lists a removed endpoint", Check: withGroup(addEndpoints(testSubnet, testOtherSubnet), removeEndpoints(testSubnet), endpointsAre(testOtherSubnet))},
		},
		Unclear: errorsUnclear + " AWS answered an empty EndpointIds with InvalidArgumentException in a run.",
	},
	"ListCustomRoutingEndpointGroups":  listGroupsCall,
	"DescribeCustomRoutingAccelerator": describeAcceleratorCall,
}
