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

package licensemanager

import (
	"context"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const reference = "https://docs.aws.amazon.com/license-manager/latest/APIReference/"

// call is a call against a fake License Manager API, after any calls it needs to set up.
type call func(ctx context.Context, f *fakeAPI) error

// against returns calls as a rule's Break or Check, made in order against one fake backed by store, which has the
// fake's resources and license configurations. It stops at the first call that fails, and returns its error.
func against(calls ...call) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addResources(store)
		f := newFakeAPI(store)
		for _, c := range calls {
			if err := c(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func spec(config string, scope string) types.LicenseSpecification {
	s := types.LicenseSpecification{LicenseConfigurationArn: aws.String(config)}
	if scope != "" {
		s.AmiAssociationScope = aws.String(scope)
	}
	return s
}

func add(resource string, config string, scope string) call {
	return func(ctx context.Context, f *fakeAPI) error {
		_, err := f.UpdateLicenseSpecificationsForResource(ctx, &licensemanager.UpdateLicenseSpecificationsForResourceInput{
			ResourceArn:              aws.String(resource),
			AddLicenseSpecifications: []types.LicenseSpecification{spec(config, scope)},
		})
		return err
	}
}

func remove(resource string, config string, scope string) call {
	return func(ctx context.Context, f *fakeAPI) error {
		_, err := f.UpdateLicenseSpecificationsForResource(ctx, &licensemanager.UpdateLicenseSpecificationsForResourceInput{
			ResourceArn:                 aws.String(resource),
			RemoveLicenseSpecifications: []types.LicenseSpecification{spec(config, scope)},
		})
		return err
	}
}

// listed returns a call that reads the license configurations of the resource, and fails unless AWS lists want,
// each as a configuration and its scope joined with " ".
func listed(resource string, want ...string) call {
	return func(ctx context.Context, f *fakeAPI) error {
		got := []string{}
		var token *string
		for {
			out, err := f.ListLicenseSpecificationsForResource(ctx, &licensemanager.ListLicenseSpecificationsForResourceInput{
				ResourceArn: aws.String(resource), MaxResults: aws.Int32(1), NextToken: token,
			})
			if err != nil {
				return err
			}
			for _, s := range out.LicenseSpecifications {
				got = append(got, aws.ToString(s.LicenseConfigurationArn)+" "+aws.ToString(s.AmiAssociationScope))
			}
			if token = out.NextToken; token == nil {
				break
			}
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("AWS lists %v, not %v", got, want)
		}
		return nil
	}
}

// configs returns n license configurations of the fake, each available.
func configs(n int) call {
	return func(ctx context.Context, f *fakeAPI) error {
		for i := range n {
			f.store.Put(configStoreType, fmt.Sprintf("arn:aws:license-manager:us-west-2:%s:license-configuration:lic-%032x", testAccount, 0xa0+i), map[string]any{"Status": "AVAILABLE"})
		}
		return nil
	}
}

// addAll returns a call that adds n license configurations configs made to the resource.
func addAll(resource string, n int) call {
	return func(ctx context.Context, f *fakeAPI) error {
		for i := range n {
			if err := add(resource, fmt.Sprintf("arn:aws:license-manager:us-west-2:%s:license-configuration:lic-%032x", testAccount, 0xa0+i), "")(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// changeUnclear is what the page of the call that changes associations leaves unclear.
const changeUnclear = "The page names InvalidParameterValueException for any value AWS doesn't take, and AWS answered every " +
	"invalid value with it in runs against real AWS: a resource or license configuration it doesn't have, a disabled license " +
	"configuration, a scope other than cross-account, a scope for a resource that isn't an AMI or on a removal, and a scope " +
	"other than the one of an association AWS has. The fake does the same. The page doesn't say what adding an association " +
	"AWS has, or removing one it doesn't have, does; AWS changed nothing and answered with success in those runs, and so " +
	"does the fake. The page names ConflictException and InvalidResourceStateException without saying when; AWS answered " +
	"a change while another change of the same resource ran with either in those runs, and the fake answers ConflictException " +
	"for a resource it holds, or InvalidResourceStateException when told to. The quotas page says a resource has at most 10 license configurations without the error code; " +
	"the fake answers InvalidParameterValueException. The page doesn't say how a hard limit counts an AMI; the fake counts " +
	"only instances and hosts. AWS took an AMI's ARN with the account as well as without it in those runs, and listed it " +
	"without, so the handler takes only the form without. AWS took an instance's ARN only with the owner's account."

// associationAPI records the License Manager calls LicenseConfigurationAssociation makes.
var associationAPI = map[string]nativetest.Call{
	"UpdateLicenseSpecificationsForResource": {
		Doc: reference + "API_UpdateLicenseSpecificationsForResource.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the resource exists",
				Break: against(add(testMissingAmi, testConfig, "")),
				Code:  invalidValue,
			},
			{
				Rule:  "the license configuration exists",
				Break: against(add(testAmi, testMissingConfig, "")),
				Code:  invalidValue,
			},
			{
				Rule:  "the license configuration is available",
				Break: against(add(testAmi, testDisabled, "")),
				Code:  invalidValue,
				Doc:   reference + "API_UpdateLicenseConfiguration.html",
			},
			{
				Rule:  "the only AmiAssociationScope is cross-account",
				Break: against(add(testAmi, testConfig, "Cross-Account")),
				Code:  invalidValue,
				Doc:   reference + "API_LicenseSpecification.html",
			},
			{
				Rule:  "AmiAssociationScope is for an AMI only",
				Break: against(add(testInstance, testConfig, crossAccount)),
				Code:  invalidValue,
				Doc:   reference + "API_LicenseSpecification.html",
			},
			{
				Rule:  "a removal takes no AmiAssociationScope",
				Break: against(add(testAmi, testConfig, crossAccount), remove(testAmi, testConfig, crossAccount)),
				Code:  invalidValue,
			},
			{
				Rule:  "an association's scope changes only by removing it and adding it again",
				Break: against(add(testAmi, testConfig, ""), add(testAmi, testConfig, crossAccount)),
				Code:  invalidValue,
			},
			{
				Rule:  "a resource has at most 10 license configurations",
				Break: against(configs(perResource+1), addAll(testAmi, perResource+1)),
				Code:  invalidValue,
				Doc:   "https://docs.aws.amazon.com/license-manager/latest/userguide/license-manager-limits.html",
			},
			{
				Rule:  "a license configuration with a hard limit takes no more resources than its licenses",
				Break: against(add(testInstance, testLimited, ""), add(testHost, testLimited, "")),
				Code:  licenseUsage,
			},
			{
				Rule: "AWS changes no license configurations of a resource in a state it can't allocate a license in, such as an instance shutting down",
				Break: against(func(ctx context.Context, f *fakeAPI) error {
					f.store.Put(resourceStoreType, testInstance, map[string]any{"State": "shutting-down"})
					return nil
				}, add(testInstance, testConfig, "")),
				Code: invalidState,
			},
			{
				Rule:  "AWS takes one change of a resource's license configurations at a time",
				Break: against(func(ctx context.Context, f *fakeAPI) error { f.hold(testAmi); return nil }, add(testAmi, testConfig, "")),
				Code:  conflict,
			},
			{
				Rule: "adding an association AWS has with the same scope changes nothing",
				Check: against(add(testAmi, testConfig, crossAccount), add(testAmi, testConfig, crossAccount),
					listed(testAmi, testConfig+" "+crossAccount)),
			},
			{
				Rule: "removing an association AWS doesn't have changes nothing",
				Check: against(add(testAmi, testConfig, ""), remove(testAmi, testOther, ""), remove(testAmi, testOther, ""),
					listed(testAmi, testConfig+" ")),
			},
		},
		Unclear: changeUnclear,
	},
	"ListLicenseSpecificationsForResource": {
		Doc: reference + "API_ListLicenseSpecificationsForResource.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the resource is one License Manager tracks",
				Break: against(listed(testAmi)),
				Code:  invalidValue,
			},
			{
				Rule: "MaxResults is from 1 to 10",
				Break: against(add(testAmi, testConfig, ""), func(ctx context.Context, f *fakeAPI) error {
					_, err := f.ListLicenseSpecificationsForResource(ctx, &licensemanager.ListLicenseSpecificationsForResourceInput{ResourceArn: aws.String(testAmi), MaxResults: aws.Int32(11)})
					return err
				}),
				Code: invalidValue,
			},
			{
				Rule:  "AWS lists each license configuration with its scope, across pages",
				Check: against(add(testAmi, testOther, ""), add(testAmi, testConfig, crossAccount), listed(testAmi, testConfig+" "+crossAccount, testOther+" ")),
			},
			{
				Rule: "AWS keeps listing the associations of a resource that is gone, and can't remove them",
				Check: against(add(testAmi, testConfig, ""), func(ctx context.Context, f *fakeAPI) error {
					f.store.Put(resourceStoreType, testAmi, map[string]any{"State": "deregistered"})
					if err := remove(testAmi, testConfig, "")(ctx, f); err == nil {
						return fmt.Errorf("AWS removed an association of an AMI that is gone")
					}
					return nil
				}, listed(testAmi, testConfig+" ")),
			},
			{
				Rule:  "a resource whose last association was removed lists none",
				Check: against(add(testAmi, testConfig, ""), remove(testAmi, testConfig, ""), listed(testAmi)),
			},
		},
		Unclear: "The page doesn't say what AWS answers for a resource it has never tracked or doesn't have. AWS answered " +
			"InvalidParameterValueException in runs against real AWS, for an AMI it had and had never tracked and for one it " +
			"didn't have, and listed none for an AMI whose last association was removed. AWS kept listing the associations of an " +
			"AMI deregistered after they were made, and answered their removal with InvalidParameterValueException. The fake does " +
			"the same. The handler takes InvalidParameterValueException as not found from a read and from a removal, which send " +
			"only the identifier's ARNs, whose form it checks first. The page doesn't give the " +
			"range of MaxResults; AWS answered InvalidParameterValueException outside 1 to 10 in those runs. The page doesn't " +
			"say how soon AWS lists a change; AWS listed it at once in those runs, and so does the fake.",
	},
	"DescribeImages": {
		Doc: ec2Reference + "API_DescribeImages.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "an AMI ID AWS doesn't have is an error",
				Break: against(describe("DescribeImages", "ami-0fffffffffffffff0", "")),
				Code:  "InvalidAMIID.NotFound",
				Doc:   ec2Reference + "errors-overview.html",
			},
			{
				Rule:  "AWS lists an AMI with its state",
				Check: against(describe("DescribeImages", "ami-0123456789abcdef0", "available")),
			},
			{
				Rule: "AWS no longer lists a deregistered AMI",
				Check: against(func(ctx context.Context, f *fakeAPI) error {
					f.store.Put(resourceStoreType, testAmi, map[string]any{"State": "deregistered"})
					return nil
				}, describe("DescribeImages", "ami-0123456789abcdef0", "")),
				Doc: "https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/deregister-ami.html",
			},
		},
		Unclear: "The page doesn't say how long AWS lists a deregistered AMI. AWS listed none for an AMI deregistered " +
			"minutes before in a run against real AWS, with IncludeDisabled set, and so does the fake. AWS answered an ID that " +
			"can't name an AMI with InvalidAMIID.Malformed in that run, which the handler doesn't take as gone.",
	},
	"DescribeInstances": {
		Doc: ec2Reference + "API_DescribeInstances.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "an instance ID AWS doesn't have is an error",
				Break: against(describe("DescribeInstances", "i-0fffffffffffffff0", "")),
				Code:  "InvalidInstanceID.NotFound",
				Doc:   ec2Reference + "errors-overview.html",
			},
			{
				Rule: "AWS lists a terminated instance with its state for a while",
				Check: against(func(ctx context.Context, f *fakeAPI) error {
					f.store.Put(resourceStoreType, testInstance, map[string]any{"State": "terminated"})
					return nil
				}, describe("DescribeInstances", "i-0123456789abcdef0", "terminated")),
			},
		},
		Unclear: "The page says AWS lists a terminated instance for about an hour, and doesn't say what it answers after; " +
			"AWS listed none for an instance terminated earlier in a run against real AWS. The fake answers " +
			"InvalidInstanceID.NotFound for an instance it doesn't have, which is harder for the handler.",
	},
	"DescribeHosts": {
		Doc: ec2Reference + "API_DescribeHosts.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "a host ID AWS doesn't have is an error",
				Break: against(describe("DescribeHosts", "h-0fffffffffffffff0", "")),
				Code:  "InvalidHostID.NotFound",
				Doc:   ec2Reference + "errors-overview.html",
			},
			{
				Rule: "AWS lists a released host with its state for a while",
				Check: against(func(ctx context.Context, f *fakeAPI) error {
					f.store.Put(resourceStoreType, testHost, map[string]any{"State": "released"})
					return nil
				}, describe("DescribeHosts", "h-0123456789abcdef0", "released")),
			},
		},
		Unclear: "The page doesn't say how long AWS lists a released host. No host was allocated for a run against real " +
			"AWS, because a Dedicated Host bills for at least an hour; the handler takes released and " +
			"released-permanent-failure as gone, and so does an ID AWS doesn't have.",
	},
}

// ec2Reference is the base of EC2's API reference.
const ec2Reference = "https://docs.aws.amazon.com/AWSEC2/latest/APIReference/"

// describe returns a call that reads the EC2 resource with the ID with the EC2 method, and fails unless AWS lists it
// in state, or lists nothing when state is "".
func describe(method string, id string, state string) call {
	return func(ctx context.Context, f *fakeAPI) error {
		got := ""
		switch method {
		case "DescribeImages":
			out, err := f.DescribeImages(ctx, &ec2.DescribeImagesInput{ImageIds: []string{id}, IncludeDisabled: aws.Bool(true)})
			if err != nil {
				return err
			}
			for _, image := range out.Images {
				got = string(image.State)
			}
		case "DescribeInstances":
			out, err := f.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
			if err != nil {
				return err
			}
			for _, r := range out.Reservations {
				got = string(r.Instances[0].State.Name)
			}
		default:
			out, err := f.DescribeHosts(ctx, &ec2.DescribeHostsInput{HostIds: []string{id}})
			if err != nil {
				return err
			}
			for _, host := range out.Hosts {
				got = string(host.State)
			}
		}
		if got != state {
			return fmt.Errorf("AWS lists %s in state %q, not %q", id, got, state)
		}
		return nil
	}
}
