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
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	reference = "https://docs.aws.amazon.com/global-accelerator/latest/api/"

	// missingAccelerator is an accelerator AWS doesn't have.
	missingAccelerator = "arn:aws:globalaccelerator::" + testAccount + ":accelerator/ffffffff-0000-4000-8000-000000000000"

	// errorsUnclear is what every page leaves unclear about errors.
	errorsUnclear = "The page lists the errors the call can return without saying which rule each one is for. The codes " +
		"the fake returns are the ones AWS answered in runs against real AWS. Every error has HTTP status 400 on the page, " +
		"including InternalServiceErrorException, AWS's own failure, so the handlers never read that one as AWS rejecting a call."
)

// call is a call against the fake, after any calls it needs to set up.
type call func(ctx context.Context, f *fake) error

// against returns calls as a rule's Break or Check, made in order against one fake backed by store, which has seed's
// accelerator and listener. It stops at the first call that fails, and returns its error.
func against(calls ...call) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		seed(store)
		f := newFake(store)
		for _, c := range calls {
			if err := c(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// createAccelerator returns a call that creates an accelerator with the name and token, changed by edit, and saves its
// ARN in arn when arn isn't nil.
func createAccelerator(name string, token string, arn *string, edit func(*globalaccelerator.CreateCustomRoutingAcceleratorInput)) call {
	return func(ctx context.Context, f *fake) error {
		in := &globalaccelerator.CreateCustomRoutingAcceleratorInput{Name: aws.String(name), IdempotencyToken: aws.String(token)}
		if edit != nil {
			edit(in)
		}
		out, err := f.CreateCustomRoutingAccelerator(ctx, in)
		if err == nil && arn != nil {
			*arn = aws.ToString(out.Accelerator.AcceleratorArn)
		}
		return err
	}
}

// updateAccelerator returns a call that updates the accelerator.
func updateAccelerator(arn string, name *string, enabled *bool) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.UpdateCustomRoutingAccelerator(ctx, &globalaccelerator.UpdateCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(arn), Name: name, Enabled: enabled})
		return err
	}
}

// deleteAccelerator returns a call that deletes the accelerator.
func deleteAccelerator(arn string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.DeleteCustomRoutingAccelerator(ctx, &globalaccelerator.DeleteCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(arn)})
		return err
	}
}

// status returns a call that reads the accelerator, and fails unless AWS reports want.
func status(arn string, want types.CustomRoutingAcceleratorStatus) call {
	return func(ctx context.Context, f *fake) error {
		out, err := f.DescribeCustomRoutingAccelerator(ctx, &globalaccelerator.DescribeCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(arn)})
		if err != nil {
			return err
		}
		if out.Accelerator.Status != want {
			return fmt.Errorf("the accelerator is %s, not %s", out.Accelerator.Status, want)
		}
		return nil
	}
}

// settle returns a call that reads the accelerator until AWS reports it DEPLOYED.
func settle(arn string) call {
	return func(ctx context.Context, f *fake) error {
		for range busyReads + 1 {
			if err := status(arn, types.CustomRoutingAcceleratorStatusDeployed)(ctx, f); err == nil {
				return nil
			}
		}
		return fmt.Errorf("the accelerator %s isn't deployed", arn)
	}
}

// inTransaction returns a call that makes AWS answer changes to the accelerator with TransactionInProgressException.
func inTransaction(arn string) call {
	return func(ctx context.Context, f *fake) error {
		f.transaction[arn] = true
		return nil
	}
}

// setFlowLogs returns a call that changes the accelerator's flow logs.
func setFlowLogs(arn string, on bool, bucket *string, prefix *string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.UpdateCustomRoutingAcceleratorAttributes(ctx, &globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput{
			AcceleratorArn: aws.String(arn), FlowLogsEnabled: aws.Bool(on), FlowLogsS3Bucket: bucket, FlowLogsS3Prefix: prefix,
		})
		return err
	}
}

// flowLogs returns a call that reads the accelerator's flow logs, and fails unless AWS reports want.
func flowLogs(arn string, want string) call {
	return func(ctx context.Context, f *fake) error {
		out, err := f.DescribeCustomRoutingAcceleratorAttributes(ctx, &globalaccelerator.DescribeCustomRoutingAcceleratorAttributesInput{AcceleratorArn: aws.String(arn)})
		if err != nil {
			return err
		}
		a := out.AcceleratorAttributes
		if got := fmt.Sprintf("%t %s %s", aws.ToBool(a.FlowLogsEnabled), aws.ToString(a.FlowLogsS3Bucket), aws.ToString(a.FlowLogsS3Prefix)); got != want {
			return fmt.Errorf("AWS reports flow logs %q, not %q", got, want)
		}
		return nil
	}
}

// tagAccelerator returns a call that tags the resource.
func tagAccelerator(arn string, tags ...types.Tag) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.TagResource(ctx, &globalaccelerator.TagResourceInput{ResourceArn: aws.String(arn), Tags: tags})
		return err
	}
}

// tagsAre returns a call that lists the resource's tags, and fails unless they are want, as key=value.
func tagsAre(arn string, want ...string) call {
	return func(ctx context.Context, f *fake) error {
		out, err := f.ListTagsForResource(ctx, &globalaccelerator.ListTagsForResourceInput{ResourceArn: aws.String(arn)})
		if err != nil {
			return err
		}
		got := []string{}
		for _, t := range out.Tags {
			got = append(got, aws.ToString(t.Key)+"="+aws.ToString(t.Value))
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			return fmt.Errorf("the tags are %v, not %v", got, want)
		}
		return nil
	}
}

func tag(key string, value string) types.Tag {
	return types.Tag{Key: aws.String(key), Value: aws.String(value)}
}

// manySDKTags returns n tags.
func manySDKTags(n int) []types.Tag {
	out := []types.Tag{}
	for i := range n {
		out = append(out, tag(fmt.Sprintf("k%d", i), "v"))
	}
	return out
}

var (
	describeAcceleratorCall = nativetest.Call{
		Doc: reference + "API_DescribeCustomRoutingAccelerator.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(status(missingAccelerator, "")), Code: codeAcceleratorNotFound},
			{
				Rule:  "the accelerator is IN_PROGRESS after a change to a listener, and DEPLOYED once AWS deploys it",
				Doc:   reference + "API_AllowCustomRoutingTraffic.html",
				Check: against(createListener(testAcceleratorArn, "t", nil, 7000, 7010), status(testAcceleratorArn, types.CustomRoutingAcceleratorStatusInProgress), settle(testAcceleratorArn)),
			},
		},
		Unclear: errorsUnclear + " The page doesn't say how long a change takes to deploy; it took up to five minutes in runs, so " +
			"the fake reports the accelerator IN_PROGRESS for a few reads after each change.",
	}

	listListenersCall = nativetest.Call{
		Doc: reference + "API_ListCustomRoutingListeners.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(listListeners(missingAccelerator, nil, nil)), Code: codeAcceleratorNotFound},
			{Rule: "MaxResults is from 1 to 100", Break: against(listListeners(testAcceleratorArn, aws.Int32(101), nil)), Code: codeInvalid},
			{Rule: "NextToken is one AWS returned", Break: against(listListeners(testAcceleratorArn, nil, aws.String("x"))), Code: codeInvalidNextToken},
			{
				Rule: "a call with NextToken lists the next page",
				Check: against(createListener(testAcceleratorArn, "a", nil, 7000, 7000), createListener(testAcceleratorArn, "b", nil, 7001, 7001),
					func(ctx context.Context, f *fake) error {
						first, err := f.ListCustomRoutingListeners(ctx, &globalaccelerator.ListCustomRoutingListenersInput{AcceleratorArn: aws.String(testAcceleratorArn), MaxResults: aws.Int32(2)})
						if err != nil {
							return err
						}
						next, err := f.ListCustomRoutingListeners(ctx, &globalaccelerator.ListCustomRoutingListenersInput{AcceleratorArn: aws.String(testAcceleratorArn), MaxResults: aws.Int32(2), NextToken: first.NextToken})
						if err != nil {
							return err
						}
						if n := len(first.Listeners) + len(next.Listeners); n != 3 || next.NextToken != nil {
							return fmt.Errorf("AWS lists %d listeners across the pages, not 3", n)
						}
						return nil
					}),
			},
		},
		Unclear: errorsUnclear + " The page doesn't name the error of a MaxResults out of range; the fake answers InvalidArgumentException.",
	}
)

// acceleratorAPI records the Global Accelerator calls CustomRoutingAccelerator makes.
var acceleratorAPI = map[string]nativetest.Call{
	"CreateCustomRoutingAccelerator": {
		Doc: reference + "API_CreateCustomRoutingAccelerator.html",
		Rules: []nativetest.Rule{
			{Rule: "a name has only letters, digits, periods, underscores, and hyphens", Break: against(createAccelerator("a b", "t", nil, nil)), Code: codeInvalid},
			{Rule: "a name has at most 64 characters", Break: against(createAccelerator(strings.Repeat("a", 65), "t", nil, nil)), Code: codeInvalid},
			{
				Rule: "a custom routing accelerator supports only IPV4",
				Break: against(createAccelerator("a", "t", nil, func(in *globalaccelerator.CreateCustomRoutingAcceleratorInput) {
					in.IpAddressType = types.IpAddressTypeDualStack
				})),
				Code: codeInvalid,
			},
			{
				Rule: "IpAddresses come from address pools the account brought to AWS",
				Doc:  "https://docs.aws.amazon.com/global-accelerator/latest/dg/using-byoip.html",
				Break: against(createAccelerator("a", "t", nil, func(in *globalaccelerator.CreateCustomRoutingAcceleratorInput) {
					in.IpAddresses = []string{"203.0.113.1"}
				})),
				Code: codeInvalid,
			},
			{
				Rule: "an accelerator has at most 50 tags",
				Doc:  "https://docs.aws.amazon.com/global-accelerator/latest/dg/tagging-in-global-accelerator.html",
				Break: against(createAccelerator("a", "t", nil, func(in *globalaccelerator.CreateCustomRoutingAcceleratorInput) {
					in.Tags = manySDKTags(maxFakeTags + 1)
				})),
				Code: codeInvalid,
			},
			{
				Rule: "the same idempotency token with the same values returns the first accelerator, and with other values makes another",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					var a, b, c string
					if err := against(createAccelerator("a", "t", &a, nil), createAccelerator("a", "t", &b, nil), createAccelerator("other", "t", &c, nil))(ctx, store); err != nil {
						return err
					}
					if a != b || a == c {
						return fmt.Errorf("the creates made %s, %s, and %s", a, b, c)
					}
					return nil
				},
			},
			{
				Rule: "a new accelerator is enabled and IN_PROGRESS until AWS deploys it",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					var arn string
					return against(createAccelerator("a", "t", &arn, nil), func(ctx context.Context, f *fake) error {
						if enabled, _ := f.store.Resource(acceleratorType, arn)["Enabled"].(bool); !enabled {
							return fmt.Errorf("the new accelerator isn't enabled")
						}
						return status(arn, types.CustomRoutingAcceleratorStatusInProgress)(ctx, f)
					})(ctx, store)
				},
			},
		},
		Unclear: errorsUnclear + " The page says a name has only letters, digits, and hyphens and doesn't start or end with a " +
			"hyphen, but AWS took periods, underscores, and a hyphen or period at either end in runs, so the fake does too. The " +
			"page says an idempotency token makes the call idempotent, but AWS made a second accelerator for the same token " +
			"with another name in a run, so the fake scopes a token to the call's values. It doesn't say what AWS does with a " +
			"token whose accelerator was deleted; the fake makes a new one. The page doesn't give the error of an address that " +
			"isn't in the account's pools, or of too many tags; the fake answers InvalidArgumentException. AWS's quota on " +
			"accelerators per account, LimitExceededException, isn't enforced.",
	},
	"DescribeCustomRoutingAccelerator": describeAcceleratorCall,
	"UpdateCustomRoutingAccelerator": {
		Doc: reference + "API_UpdateCustomRoutingAccelerator.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(updateAccelerator(missingAccelerator, aws.String("a"), nil)), Code: codeAcceleratorNotFound},
			{Rule: "a name has only letters, digits, periods, underscores, and hyphens", Break: against(updateAccelerator(testAcceleratorArn, aws.String("a/b"), nil)), Code: codeInvalid},
			{Rule: "AWS changes nothing while another transaction is in progress", Break: against(inTransaction(testAcceleratorArn), updateAccelerator(testAcceleratorArn, nil, aws.Bool(false))), Code: codeTransaction},
			{
				Rule: "a change keeps the ARN, and the accelerator is IN_PROGRESS until AWS deploys it",
				Check: against(updateAccelerator(testAcceleratorArn, aws.String("renamed"), aws.Bool(false)), status(testAcceleratorArn, types.CustomRoutingAcceleratorStatusInProgress),
					func(ctx context.Context, f *fake) error {
						a := f.store.Resource(acceleratorType, testAcceleratorArn)
						if a["Name"] != "renamed" || a["Enabled"] != false {
							return fmt.Errorf("the accelerator is %v", a)
						}
						return nil
					}),
			},
		},
		Unclear: errorsUnclear + " The page names TransactionInProgressException without saying when AWS returns it; changes to " +
			"an accelerator that was IN_PROGRESS, and several changes sent at once, all succeeded in runs. The fake returns it only " +
			"when a test asks for it.",
	},
	"DeleteCustomRoutingAccelerator": {
		Doc: reference + "API_DeleteCustomRoutingAccelerator.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(deleteAccelerator(missingAccelerator)), Code: codeAcceleratorNotFound},
			{Rule: "the accelerator is disabled", Break: against(deleteAccelerator(testAcceleratorArn)), Code: codeNotDisabled},
			{
				Rule:  "AWS deletes a disabled accelerator only once the change is deployed",
				Break: against(createAccelerator("a", "t", nil, func(in *globalaccelerator.CreateCustomRoutingAcceleratorInput) { in.Enabled = aws.Bool(false) }), deleteLast()),
				Code:  codeNotDisabled,
			},
			{
				Rule:  "the accelerator has no listeners",
				Break: against(updateAccelerator(testAcceleratorArn, nil, aws.Bool(false)), settle(testAcceleratorArn), deleteAccelerator(testAcceleratorArn)),
				Code:  codeListenerFound,
			},
			{Rule: "AWS changes nothing while another transaction is in progress", Break: against(inTransaction(testAcceleratorArn), deleteAccelerator(testAcceleratorArn)), Code: codeTransaction},
			{
				Rule: "a deleted accelerator is gone at once",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					var arn string
					err := against(createAccelerator("a", "t", &arn, func(in *globalaccelerator.CreateCustomRoutingAcceleratorInput) { in.Enabled = aws.Bool(false) }),
						func(ctx context.Context, f *fake) error { return settle(arn)(ctx, f) },
						func(ctx context.Context, f *fake) error { return deleteAccelerator(arn)(ctx, f) },
						func(ctx context.Context, f *fake) error { return status(arn, "")(ctx, f) },
					)(ctx, store)
					if !awsapi.HasCode(err, codeAcceleratorNotFound) {
						return fmt.Errorf("AWS still has the deleted accelerator: %v", err)
					}
					return nil
				},
			},
		},
		Unclear: errorsUnclear + " The page says to disable the accelerator first, but not that AWS also refuses a disabled " +
			"accelerator whose change is still IN_PROGRESS, with AcceleratorNotDisabledException, as it did in a run. The fake does too.",
	},
	"ListCustomRoutingAccelerators": {
		Doc: reference + "API_ListCustomRoutingAccelerators.html",
		Rules: []nativetest.Rule{
			{Rule: "MaxResults is from 1 to 100", Break: against(listAccelerators(aws.Int32(0), nil)), Code: codeInvalid},
			{Rule: "NextToken is one AWS returned", Break: against(listAccelerators(nil, aws.String("x"))), Code: codeInvalidNextToken},
			{
				Rule: "a call with NextToken lists the next page",
				Check: against(createAccelerator("a", "a", nil, nil), createAccelerator("b", "b", nil, nil), func(ctx context.Context, f *fake) error {
					first, err := f.ListCustomRoutingAccelerators(ctx, &globalaccelerator.ListCustomRoutingAcceleratorsInput{MaxResults: aws.Int32(2)})
					if err != nil {
						return err
					}
					next, err := f.ListCustomRoutingAccelerators(ctx, &globalaccelerator.ListCustomRoutingAcceleratorsInput{MaxResults: aws.Int32(2), NextToken: first.NextToken})
					if err != nil {
						return err
					}
					if n := len(first.Accelerators) + len(next.Accelerators); n != 3 || next.NextToken != nil {
						return fmt.Errorf("AWS lists %d accelerators across the pages, not 3", n)
					}
					return nil
				}),
			},
		},
		Unclear: errorsUnclear + " The page doesn't say whether the list has accelerators AWS is deleting; deletes were immediate " +
			"in runs, so the fake lists none.",
	},
	"DescribeCustomRoutingAcceleratorAttributes": {
		Doc: reference + "API_DescribeCustomRoutingAcceleratorAttributes.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(flowLogs(missingAccelerator, "")), Code: codeAcceleratorNotFound},
			{Rule: "flow logs are off by default", Check: against(flowLogs(testAcceleratorArn, "false  "))},
			{
				Rule:  "AWS keeps and reports the bucket and prefix of flow logs that are turned off",
				Check: against(setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), aws.String("p")), setFlowLogs(testAcceleratorArn, false, nil, nil), flowLogs(testAcceleratorArn, "false "+testBucket+" p")),
			},
		},
		Unclear: errorsUnclear + " The page doesn't say that AWS keeps the bucket and prefix of flow logs that are off; it did in runs.",
	},
	"UpdateCustomRoutingAcceleratorAttributes": {
		Doc: reference + "API_UpdateCustomRoutingAcceleratorAttributes.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(setFlowLogs(missingAccelerator, false, nil, nil)), Code: codeAcceleratorNotFound},
			{Rule: "FlowLogsS3Bucket and FlowLogsS3Prefix are required when FlowLogsEnabled is true", Break: against(setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), nil)), Code: codeInvalid},
			{Rule: "the prefix isn't empty", Break: against(setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), aws.String(""))), Code: codeInvalid},
			{Rule: "the prefix has at most 1024 characters", Break: against(setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), aws.String(strings.Repeat("p", 1025)))), Code: codeInvalid},
			{
				Rule:  "the bucket exists and lets Global Accelerator write to it",
				Doc:   "https://docs.aws.amazon.com/global-accelerator/latest/dg/monitoring-global-accelerator.flow-logs.html",
				Break: against(setFlowLogs(testAcceleratorArn, true, aws.String("missing-bucket"), aws.String("p"))),
				Code:  codeInvalid,
			},
			{
				Rule:  "turning on flow logs that are on fails, even with the same bucket and prefix",
				Break: against(setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), aws.String("p")), setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), aws.String("p"))),
				Code:  codeInvalid,
			},
			{
				Rule:  "AWS changes nothing while another transaction is in progress",
				Break: against(inTransaction(testAcceleratorArn), setFlowLogs(testAcceleratorArn, false, nil, nil)),
				Code:  codeTransaction,
			},
			{
				Rule: "turning on flow logs without a prefix uses the prefix AWS kept",
				Check: against(setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), aws.String("p")), setFlowLogs(testAcceleratorArn, false, nil, nil),
					setFlowLogs(testAcceleratorArn, true, aws.String(testBucket), nil), flowLogs(testAcceleratorArn, "true "+testBucket+" p")),
			},
		},
		Unclear: errorsUnclear + " The page says the bucket and prefix are required when flow logs are on, but AWS took a call " +
			"without the prefix when it kept one, and answered a call that turns on flow logs that are on with " +
			"InvalidArgumentException, saying the subscription already exists, in runs. It doesn't give the longest prefix; " +
			"AWS took 1024 characters and refused 1025 in a run.",
	},
	"ListTagsForResource": {
		Doc: reference + "API_ListTagsForResource.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(tagsAre(missingAccelerator)), Code: codeAcceleratorNotFound},
			{
				Rule:  "only accelerators have tags",
				Doc:   "https://docs.aws.amazon.com/global-accelerator/latest/dg/tagging-in-global-accelerator.html",
				Break: against(tagsAre(testListenerArn)),
				Code:  codeInvalid,
			},
			{
				Rule: "AWS lists the tags the create set",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					var arn string
					return against(createAccelerator("a", "t", &arn, func(in *globalaccelerator.CreateCustomRoutingAcceleratorInput) { in.Tags = []types.Tag{tag("a", "1")} }),
						func(ctx context.Context, f *fake) error { return tagsAre(arn, "a=1")(ctx, f) })(ctx, store)
				},
			},
		},
		Unclear: errorsUnclear + " The page names ListenerNotFoundException and EndpointGroupNotFoundException, but AWS answered " +
			"a listener's ARN with InvalidArgumentException in a run, because it tags only accelerators.",
	},
	"TagResource": {
		Doc: reference + "API_TagResource.html",
		Rules: []nativetest.Rule{
			{Rule: "the accelerator exists", Break: against(tagAccelerator(missingAccelerator, tag("a", "1"))), Code: codeAcceleratorNotFound},
			{Rule: "only accelerators have tags", Break: against(tagAccelerator(testListenerArn, tag("a", "1"))), Code: codeInvalid},
			{Rule: "a key has 1 to 128 characters", Break: against(tagAccelerator(testAcceleratorArn, tag(strings.Repeat("k", 129), "1"))), Code: codeInvalid, Doc: reference + "API_Tag.html"},
			{Rule: "an accelerator has at most 50 tags", Break: against(tagAccelerator(testAcceleratorArn, manySDKTags(maxFakeTags+1)...)), Code: codeInvalid},
			{Rule: "a tag replaces the value of its key", Check: against(tagAccelerator(testAcceleratorArn, tag("a", "1")), tagAccelerator(testAcceleratorArn, tag("a", "2")), tagsAre(testAcceleratorArn, "a=2"))},
		},
		Unclear: errorsUnclear,
	},
	"UntagResource": {
		Doc: reference + "API_UntagResource.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the accelerator exists",
				Break: against(func(ctx context.Context, f *fake) error {
					_, err := f.UntagResource(ctx, &globalaccelerator.UntagResourceInput{ResourceArn: aws.String(missingAccelerator), TagKeys: []string{"a"}})
					return err
				}),
				Code: codeAcceleratorNotFound,
			},
			{
				Rule: "the keys' tags are removed, and a key without a tag is ignored",
				Check: against(tagAccelerator(testAcceleratorArn, tag("a", "1"), tag("b", "2")), func(ctx context.Context, f *fake) error {
					_, err := f.UntagResource(ctx, &globalaccelerator.UntagResourceInput{ResourceArn: aws.String(testAcceleratorArn), TagKeys: []string{"a", "c"}})
					return err
				}, tagsAre(testAcceleratorArn, "b=2")),
			},
		},
		Unclear: errorsUnclear + " The page doesn't say what AWS does with a key the accelerator has no tag for; the fake ignores it.",
	},
	"ListCustomRoutingListeners": listListenersCall,
}

// deleteLast returns a call that deletes the newest accelerator.
func deleteLast() call {
	return func(ctx context.Context, f *fake) error {
		arns := f.store.List(acceleratorType)
		for _, arn := range arns {
			if arn != testAcceleratorArn {
				return deleteAccelerator(arn)(ctx, f)
			}
		}
		return fmt.Errorf("no accelerator to delete")
	}
}

// listAccelerators returns a call that lists accelerators.
func listAccelerators(maxResults *int32, nextToken *string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.ListCustomRoutingAccelerators(ctx, &globalaccelerator.ListCustomRoutingAcceleratorsInput{MaxResults: maxResults, NextToken: nextToken})
		return err
	}
}

// listListeners returns a call that lists the accelerator's listeners.
func listListeners(arn string, maxResults *int32, nextToken *string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.ListCustomRoutingListeners(ctx, &globalaccelerator.ListCustomRoutingListenersInput{AcceleratorArn: aws.String(arn), MaxResults: maxResults, NextToken: nextToken})
		return err
	}
}

// createListener returns a call that creates a listener of the accelerator with one port range, and saves its ARN in
// arn when arn isn't nil.
func createListener(acceleratorArn string, token string, arn *string, from int32, to int32) call {
	return func(ctx context.Context, f *fake) error {
		out, err := f.CreateCustomRoutingListener(ctx, &globalaccelerator.CreateCustomRoutingListenerInput{
			AcceleratorArn: aws.String(acceleratorArn), IdempotencyToken: aws.String(token),
			PortRanges: []types.PortRange{{FromPort: aws.Int32(from), ToPort: aws.Int32(to)}},
		})
		if err == nil && arn != nil {
			*arn = aws.ToString(out.Listener.ListenerArn)
		}
		return err
	}
}
