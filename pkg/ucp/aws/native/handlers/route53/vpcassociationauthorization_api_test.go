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

package route53

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	route53Reference = "https://docs.aws.amazon.com/Route53/latest/APIReference/API_"

	// route53Quotas is the guide's page of Route 53's quotas.
	route53Quotas = "https://docs.aws.amazon.com/Route53/latest/DeveloperGuide/DNSLimitations.html"

	// vpcDoc is the page of the VPC type every call takes or returns.
	vpcDoc = route53Reference + "VPC.html"

	// liveNote is what the record of each call says about what the API reference leaves out.
	liveNote = "Live calls got NoSuchHostedZone (404) for a zone Route 53 doesn't have, including one deleted while it " +
		"still had authorizations, and for an ID in lowercase (\"You must enter the resource ID in uppercase\"); a " +
		"zone ID longer than 32 characters got InvalidInput. The page doesn't say when a change shows in " +
		"ListVPCAssociationAuthorizations; live lists showed it at once, but the fake returns the earlier list for " +
		"two lists after a change, and the handler's Progress lists until it shows the change. "
)

// fakeIn returns a fake backed by store, with the fake's hosted zones.
func fakeIn(store *awsfake.CloudControl) *fake {
	addZones(store)
	return newFake(store)
}

// createIn creates the authorization of the VPC in a fake backed by store.
func createIn(ctx context.Context, store *awsfake.CloudControl, zone string, region string, id string) error {
	_, err := fakeIn(store).CreateVPCAssociationAuthorization(ctx, &route53.CreateVPCAssociationAuthorizationInput{
		HostedZoneId: aws.String(zone),
		VPC:          &types.VPC{VPCId: aws.String(id), VPCRegion: types.VPCRegion(region)},
	}, inRegion(testRegion))
	return err
}

// deleteIn deletes the authorization of the VPC in a fake backed by store.
func deleteIn(ctx context.Context, store *awsfake.CloudControl, zone string, region string, id string) error {
	_, err := fakeIn(store).DeleteVPCAssociationAuthorization(ctx, &route53.DeleteVPCAssociationAuthorizationInput{
		HostedZoneId: aws.String(zone),
		VPC:          &types.VPC{VPCId: aws.String(id), VPCRegion: types.VPCRegion(region)},
	}, inRegion(testRegion))
	return err
}

// listIn lists the zone's authorizations in f, one page of at most limit, or the default when limit is 0.
func listIn(ctx context.Context, f *fake, zone string, limit int32, token *string) (*route53.ListVPCAssociationAuthorizationsOutput, error) {
	in := &route53.ListVPCAssociationAuthorizationsInput{HostedZoneId: aws.String(zone), NextToken: token}
	if limit != 0 {
		in.MaxResults = aws.Int32(limit)
	}
	return f.ListVPCAssociationAuthorizations(ctx, in, inRegion(testRegion))
}

// vpcsOf returns the VPCs of a list as VPCRegion|VPCId.
func vpcsOf(out *route53.ListVPCAssociationAuthorizationsOutput) []string {
	keys := []string{}
	for _, v := range out.VPCs {
		keys = append(keys, string(v.VPCRegion)+"|"+aws.ToString(v.VPCId))
	}
	return keys
}

// zoneRule is the rule every call shares: the hosted zone exists, and its ID is at most 32 characters. call makes the
// call for a zone.
func zoneRule(call func(ctx context.Context, store *awsfake.CloudControl, zone string) error) []nativetest.Rule {
	return []nativetest.Rule{
		{
			Rule: "the hosted zone exists, and its ID is in uppercase",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := call(ctx, store, strings.ToLower(testZone)); err == nil || !strings.Contains(err.Error(), noSuchZone) {
					return fmt.Errorf("the fake took a zone ID in lowercase: %v", err)
				}
				return call(ctx, store, missingZone)
			},
			Code: noSuchZone,
		},
		{
			Rule: "the hosted zone ID is at most 32 characters",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				return call(ctx, store, "Z"+strings.Repeat("A", 32))
			},
			Code: invalidInput,
		},
	}
}

// changeRules are the rules a create and a delete share. call makes the call for a VPC of the zone.
func changeRules(call func(ctx context.Context, store *awsfake.CloudControl, zone string, region string, id string) error) []nativetest.Rule {
	return append(zoneRule(func(ctx context.Context, store *awsfake.CloudControl, zone string) error {
		return call(ctx, store, zone, testRegion, testVPC)
	}),
		nativetest.Rule{
			Rule: "VPC sets VPCId and VPCRegion",
			Doc:  vpcDoc,
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := call(ctx, store, testZone, "", testVPC); err == nil {
					return fmt.Errorf("the fake took a VPC without VPCRegion")
				}
				return call(ctx, store, testZone, testRegion, "")
			},
			Code: invalidInput,
		},
		nativetest.Rule{
			Rule: "VPCRegion is one of the values the VPC type lists",
			Doc:  vpcDoc,
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				return call(ctx, store, testZone, "xx-fake-1", testVPC)
			},
			Code: invalidInput,
		},
		nativetest.Rule{
			Rule: "VPCId is at most 1024 characters",
			Doc:  vpcDoc,
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				return call(ctx, store, testZone, testRegion, "vpc-"+strings.Repeat("a", 1021))
			},
			Code: invalidInput,
		},
		nativetest.Rule{
			Rule: "VPCId is a valid VPC ID: vpc- and at least 8 lowercase hex digits, as live calls showed",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				for _, id := range []string{"notavpc", "vpc-1234567", "VPC-12345678", "vpc-0123456789ABCDEF0"} {
					if err := call(ctx, store, testZone, testRegion, id); err == nil || !strings.Contains(err.Error(), invalidVPCID) {
						return fmt.Errorf("the fake took %s: %v", id, err)
					}
				}
				return call(ctx, store, testZone, testRegion, "vpc-0123456789abcdefg")
			},
			Code: invalidVPCID,
		},
		nativetest.Rule{
			Rule: "a change while another change to the zone's authorizations is in progress gets ConcurrentModification",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				f := fakeIn(store)
				f.hold(testZone, concurrentModification)
				_, err := f.CreateVPCAssociationAuthorization(ctx, &route53.CreateVPCAssociationAuthorizationInput{
					HostedZoneId: aws.String(testZone), VPC: &types.VPC{VPCId: aws.String(testVPC), VPCRegion: testRegion},
				}, inRegion(testRegion))
				if err == nil || !strings.Contains(err.Error(), concurrentModification) {
					return fmt.Errorf("the fake took a create for a busy zone: %v", err)
				}
				if err := createIn(ctx, store, otherZone, testRegion, testVPC); err != nil {
					return fmt.Errorf("another zone is busy too: %w", err)
				}
				_, err = f.DeleteVPCAssociationAuthorization(ctx, &route53.DeleteVPCAssociationAuthorizationInput{
					HostedZoneId: aws.String(testZone), VPC: &types.VPC{VPCId: aws.String(testVPC), VPCRegion: testRegion},
				}, inRegion(testRegion))
				return err
			},
			Code: concurrentModification,
		},
	)
}

// authorizationAPI records the Route 53 calls VPCAssociationAuthorization makes.
var authorizationAPI = map[string]nativetest.Call{
	"CreateVPCAssociationAuthorization": {
		Doc: route53Reference + "CreateVPCAssociationAuthorization.html",
		Rules: append(changeRules(createIn), nativetest.Rule{
			Rule: "a create of an authorization the zone has succeeds, and the zone keeps one",
			Check: func(ctx context.Context, store *awsfake.CloudControl) error {
				for range 2 {
					if err := createIn(ctx, store, testZone, testRegion, testVPC); err != nil {
						return err
					}
				}
				if got := fakeIn(store).authorized(testZone); !slices.Equal(got, []string{testRegion + "|" + testVPC}) {
					return fmt.Errorf("got %v", got)
				}
				return nil
			},
		}, nativetest.Rule{
			Rule: "a zone has at most 1000 authorizations, and a create of one it has still succeeds at the quota",
			Doc:  route53Quotas,
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				for i := range zoneQuota {
					id := fmt.Sprintf("vpc-%08x", i)
					store.Put(authorizationType, testZone+"|"+testRegion+"|"+id, props(testZone, testRegion, id))
				}
				if err := createIn(ctx, store, testZone, testRegion, "vpc-00000000"); err != nil {
					return fmt.Errorf("the fake rejected a create of an authorization the zone has: %w", err)
				}
				return createIn(ctx, store, testZone, testRegion, testVPC)
			},
			Code: tooMany,
		}, nativetest.Rule{
			Rule: "a create takes a public zone, a VPC Route 53 can't see, and a Region of another partition, as live calls showed",
			Check: func(ctx context.Context, store *awsfake.CloudControl) error {
				for _, c := range [][3]string{{publicZone, testRegion, testVPC}, {testZone, testRegion, "vpc-12345678"}, {testZone, "cn-north-1", testVPC}, {testZone, "us-gov-west-1", testVPC}} {
					if err := createIn(ctx, store, c[0], c[1], c[2]); err != nil {
						return fmt.Errorf("the fake rejected %v: %w", c, err)
					}
				}
				return nil
			},
		}),
		Unclear: liveNote + "The page says the zone is private, but a live create for a public zone succeeded, and so did " +
			"one for a VPC that doesn't exist, one for a VPC in the zone's own account, and a second create of the same " +
			"authorization. Live calls answered a VPC ID that isn't vpc- and at least 8 lowercase hex digits with " +
			"InvalidVPCId, and took one of 1024 characters. AWS's validation error for a VPCRegion it doesn't take names " +
			"only the 34 Regions of the aws partition, but live creates for cn-north-1, us-gov-west-1, us-iso-east-1, and " +
			"eusc-de-east-1 succeeded, so the schema takes every value of the VPC type's list. Thirty creates sent at once for one zone " +
			"got ConcurrentModification (400) for five of them. The page doesn't list PriorRequestNotComplete, which " +
			"Route 53 returns for other changes to a zone; the SDK retries it as a throttle, and the handler treats both " +
			"codes as a busy zone. The page names TooManyVPCAssociationAuthorizations but not the limit; the quotas page " +
			"gives 1000 authorizations, which the fake enforces per zone, as the error's text says. It wasn't tried live.",
	},
	"ListVPCAssociationAuthorizations": {
		Doc: route53Reference + "ListVPCAssociationAuthorizations.html",
		Rules: append(zoneRule(func(ctx context.Context, store *awsfake.CloudControl, zone string) error {
			_, err := listIn(ctx, fakeIn(store), zone, 0, nil)
			return err
		}),
			nativetest.Rule{
				Rule: "MaxResults is a positive integer, as a live call showed",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					_, err := listIn(ctx, fakeIn(store), testZone, -1, nil)
					return err
				},
				Code: invalidInput,
			},
			nativetest.Rule{
				Rule: "NextToken is one a list of the same zone returned",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					for i := range 3 {
						if err := createIn(ctx, store, otherZone, testRegion, fmt.Sprintf("vpc-%08x", i)); err != nil {
							return err
						}
					}
					f := fakeIn(store)
					f.stale = map[string]*staleList{}
					page, err := listIn(ctx, f, otherZone, 1, nil)
					if err != nil || page.NextToken == nil {
						return fmt.Errorf("the fake returned no NextToken: %v", err)
					}
					for _, token := range []string{"page--1", "page-1", "token-99", "Z222222VVVVVVV", ""} {
						if _, err := listIn(ctx, f, otherZone, 1, aws.String(token)); err == nil || !strings.Contains(err.Error(), invalidToken) {
							return fmt.Errorf("the fake took the token %q: %v", token, err)
						}
					}
					if _, err := listIn(ctx, f, otherZone, 1, page.NextToken); err != nil {
						return fmt.Errorf("the fake rejected the token it returned: %w", err)
					}
					_, err = listIn(ctx, f, testZone, 1, page.NextToken)
					return err
				},
				Code: invalidToken,
			},
			nativetest.Rule{
				Rule: "a list returns up to 50 VPCs, or MaxResults, and NextToken while there are more",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					for i := range 60 {
						if err := createIn(ctx, store, testZone, testRegion, fmt.Sprintf("vpc-%08x", i)); err != nil {
							return err
						}
					}
					f := fakeIn(store)
					want := f.authorized(testZone)
					first, err := listIn(ctx, f, testZone, 0, nil)
					if err != nil {
						return err
					}
					if len(first.VPCs) != 50 || first.NextToken == nil {
						return fmt.Errorf("the first page has %d VPCs and token %v", len(first.VPCs), first.NextToken)
					}
					second, err := listIn(ctx, f, testZone, 7, first.NextToken)
					if err != nil {
						return err
					}
					third, err := listIn(ctx, f, testZone, 7, second.NextToken)
					if err != nil {
						return err
					}
					if got := slices.Concat(vpcsOf(first), vpcsOf(second), vpcsOf(third)); !slices.Equal(got, want) || third.NextToken != nil {
						return fmt.Errorf("the pages hold %d VPCs, not %d, and end with token %v", len(got), len(want), third.NextToken)
					}
					return nil
				},
			},
			nativetest.Rule{
				Rule: "a zone with no authorizations lists none",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					out, err := listIn(ctx, fakeIn(store), otherZone, 0, nil)
					if err != nil || len(out.VPCs) != 0 || out.NextToken != nil {
						return fmt.Errorf("got %v, %v", out, err)
					}
					return nil
				},
			},
		),
		Unclear: liveNote + "The page says VPCs has at least one item, but a live list of a zone with no authorizations " +
			"returned an empty VPCs. A live list with MaxResults 101 returned a page, so the page's limit isn't 100; the " +
			"handler asks for 100. Live lists returned VPCs sorted by Region and then VPC ID, and the zone ID without the " +
			"/hostedzone/ prefix, whichever form the call sent.",
	},
	"DeleteVPCAssociationAuthorization": {
		Doc: route53Reference + "DeleteVPCAssociationAuthorization.html",
		Rules: append(changeRules(deleteIn), nativetest.Rule{
			Rule: "the zone authorizes the VPC",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := createIn(ctx, store, testZone, "eu-west-1", testVPC); err != nil {
					return err
				}
				return deleteIn(ctx, store, testZone, testRegion, testVPC)
			},
			Code: authorizationNotFound,
		}, nativetest.Rule{
			Rule: "a delete removes only the VPC's authorization of the zone",
			Check: func(ctx context.Context, store *awsfake.CloudControl) error {
				for _, c := range [][2]string{{testZone, testVPC}, {testZone, otherVPC}, {otherZone, testVPC}} {
					if err := createIn(ctx, store, c[0], testRegion, c[1]); err != nil {
						return err
					}
				}
				if err := deleteIn(ctx, store, testZone, testRegion, testVPC); err != nil {
					return err
				}
				f := fakeIn(store)
				if got := slices.Concat(f.authorized(testZone), f.authorized(otherZone)); !slices.Equal(got, []string{testRegion + "|" + otherVPC, testRegion + "|" + testVPC}) {
					return fmt.Errorf("got %v", got)
				}
				return nil
			},
		}),
		Unclear: liveNote + "Live calls got VPCAssociationAuthorizationNotFound (404) for an authorization the zone doesn't " +
			"have, and NoSuchHostedZone for a zone deleted while it still had authorizations, so the handler takes both as " +
			"the authorization being gone. Thirty deletes sent at once for one zone got ConcurrentModification (400) for " +
			"eight of them. The page says the delete doesn't disassociate a VPC already associated with the zone; that " +
			"needs DisassociateVPCFromHostedZone from the VPC's account, which the handler never calls.",
	},
}
