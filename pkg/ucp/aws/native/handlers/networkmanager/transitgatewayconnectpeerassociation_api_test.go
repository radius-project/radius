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

package networkmanager

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	managerReference = "https://docs.aws.amazon.com/networkmanager/latest/APIReference/"

	// managerErrorsUnclear is what the pages of the Network Manager calls leave unclear about their errors.
	managerErrorsUnclear = "The page names ValidationException, ResourceNotFoundException, and ConflictException without saying " +
		"which input causes which. The fake answers as AWS did in runs against real AWS. It never answers ConflictException, " +
		"which the page says AWS returns when the change could leave a resource inconsistent, because no run showed when; " +
		"the handler answers it with 409, and tests inject it."
)

// peerAssocCall is a call against a fake Network Manager API, after any calls it needs to set up.
type peerAssocCall func(ctx context.Context, f *peerAssocFake) error

// peerAssocAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's global networks, devices, and Connect peers. It stops at the first call that fails, and returns its
// error.
func peerAssocAgainst(calls ...peerAssocCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addNetworks(store)
		f := newPeerAssocFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// associate returns a call that associates the Connect peer with the device, and the link when it isn't "", in
// testNetwork.
func associate(arn string, device string, link string) peerAssocCall {
	return associateIn(testNetwork, arn, device, link)
}

func associateIn(network string, arn string, device string, link string) peerAssocCall {
	return func(ctx context.Context, f *peerAssocFake) error {
		in := &networkmanager.AssociateTransitGatewayConnectPeerInput{GlobalNetworkId: aws.String(network), TransitGatewayConnectPeerArn: aws.String(arn), DeviceId: aws.String(device)}
		if link != "" {
			in.LinkId = aws.String(link)
		}
		_, err := f.AssociateTransitGatewayConnectPeer(ctx, in)
		return err
	}
}

func disassociate(network string, arn string) peerAssocCall {
	return func(ctx context.Context, f *peerAssocFake) error {
		_, err := f.DisassociateTransitGatewayConnectPeer(ctx, &networkmanager.DisassociateTransitGatewayConnectPeerInput{GlobalNetworkId: aws.String(network), TransitGatewayConnectPeerArn: aws.String(arn)})
		return err
	}
}

// listAssociations returns a call that reads the associations of the network, of the Connect peers arns when there
// are any, and fails unless AWS lists want, each as its Connect peer's ID and state, such as tgw-connect-peer-0123
// PENDING.
func listAssociations(network string, arns []string, want ...string) peerAssocCall {
	return func(ctx context.Context, f *peerAssocFake) error {
		got := []string{}
		pages := networkmanager.NewGetTransitGatewayConnectPeerAssociationsPaginator(f, &networkmanager.GetTransitGatewayConnectPeerAssociationsInput{GlobalNetworkId: aws.String(network), TransitGatewayConnectPeerArns: arns})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			for _, a := range page.TransitGatewayConnectPeerAssociations {
				arn := aws.ToString(a.TransitGatewayConnectPeerArn)
				got = append(got, arn[strings.LastIndex(arn, "/")+1:]+" "+string(a.State))
			}
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("AWS lists %v, not %v", got, want)
		}
		return nil
	}
}

// listRegistrations returns a call that reads the registrations of the global network, of the transit gateways arns
// when there are any, and fails unless AWS lists want, each as its transit gateway's ARN and state.
func listRegistrations(network string, arns []string, want ...string) peerAssocCall {
	return func(ctx context.Context, f *peerAssocFake) error {
		got := []string{}
		pages := networkmanager.NewGetTransitGatewayRegistrationsPaginator(f, &networkmanager.GetTransitGatewayRegistrationsInput{GlobalNetworkId: aws.String(network), TransitGatewayArns: arns})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			for _, r := range page.TransitGatewayRegistrations {
				got = append(got, aws.ToString(r.TransitGatewayArn)+" "+string(r.State.Code))
			}
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("AWS lists %v, not %v", got, want)
		}
		return nil
	}
}

// peerAssocAPI records the AWS calls TransitGatewayConnectPeerAssociation makes.
var peerAssocAPI = map[string]nativetest.Call{
	"AssociateTransitGatewayConnectPeer": {
		Doc: managerReference + "API_AssociateTransitGatewayConnectPeer.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the device exists in the global network",
				Break: peerAssocAgainst(associateIn(testOtherNetwork, testPeerArn, testDevice, "")),
				Code:  validationCode,
			},
			{
				Rule:  "the Connect peer was created on a transit gateway registered in the global network",
				Break: peerAssocAgainst(associate(testUnregisteredArn, testDevice, "")),
				Code:  notFoundCode,
			},
			{
				Rule: "the Connect peer's transit gateway is registered with the global network, not another one",
				Break: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					register(f.store, testOtherNetwork, testUnregisteredGatewayArn, "AVAILABLE")
					return associate(testUnregisteredArn, testDevice, "")(ctx, f)
				}),
				Code: notFoundCode,
			},
			{
				Rule:  "a link must be associated with the device",
				Break: peerAssocAgainst(associate(testPeerArn, testOtherDevice, testLink)),
				Code:  validationCode,
			},
			{
				Rule:  "a Connect peer can't be associated with more than one device and link",
				Break: peerAssocAgainst(associate(testPeerArn, testDevice, ""), associate(testPeerArn, testOtherDevice, "")),
				Code:  validationCode,
			},
			{
				Rule:  "GlobalNetworkId, DeviceId, and LinkId are at most 50 characters",
				Break: peerAssocAgainst(associate(testPeerArn, testDevice, "link-"+strings.Repeat("0", 50))),
				Code:  validationCode,
			},
			{
				Rule:  "TransitGatewayConnectPeerArn is at most 500 characters",
				Break: peerAssocAgainst(associate(testPeerArn+strings.Repeat("0", 500), testDevice, "")),
				Code:  validationCode,
			},
			{
				Rule:  "a new association is PENDING, then AVAILABLE",
				Doc:   managerReference + "API_TransitGatewayConnectPeerAssociation.html",
				Check: peerAssocAgainst(associate(testPeerArn, testDevice, testLink), listAssociations(testNetwork, nil, "tgw-connect-peer-01231231231231231 PENDING"), listAssociations(testNetwork, nil, "tgw-connect-peer-01231231231231231 AVAILABLE")),
			},
		},
		Unclear: managerErrorsUnclear + " The page doesn't say what AWS answers for a Connect peer EC2 is still creating, or whose " +
			"transit gateway is still registering with the global network. AWS answered ResourceNotFoundException for the " +
			"Connect peer in both cases in a run against real AWS, and so does the fake. The page doesn't say what AWS " +
			"answers for an association the Connect peer already has: AWS answered one with the same device and link with " +
			"the association, any other with ValidationException, and one sent while AWS removed the Connect peer's " +
			"association with a new association, in that run, and so does the fake. AWS showed a new association as AVAILABLE " +
			"within a second in that run; the fake shows it PENDING for a read first.",
	},
	"DisassociateTransitGatewayConnectPeer": {
		Doc: managerReference + "API_DisassociateTransitGatewayConnectPeer.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the global network exists",
				Break: peerAssocAgainst(disassociate("global-network-07897897897897897", testPeerArn)),
				Code:  validationCode,
			},
			{
				Rule:  "the Connect peer has an association in the global network",
				Break: peerAssocAgainst(disassociate(testNetwork, testPeerArn)),
				Code:  notFoundCode,
			},
			{
				Rule:  "a disassociated association is DELETING, then DELETED",
				Doc:   managerReference + "API_TransitGatewayConnectPeerAssociation.html",
				Check: peerAssocAgainst(associate(testPeerArn, testDevice, ""), disassociate(testNetwork, testPeerArn), listAssociations(testNetwork, nil, "tgw-connect-peer-01231231231231231 DELETING"), listAssociations(testNetwork, nil, "tgw-connect-peer-01231231231231231 DELETED")),
			},
		},
		Unclear: managerErrorsUnclear + " AWS answered a disassociation of an association it was removing with " +
			"ResourceNotFoundException in a run against real AWS, and so does the fake. The page doesn't say whether AWS " +
			"keeps listing a removed association as DELETED; AWS stopped listing it within a second in that run, and the fake " +
			"keeps listing it, also next to a new association of the same Connect peer.",
	},
	"GetTransitGatewayConnectPeerAssociations": {
		Doc: managerReference + "API_GetTransitGatewayConnectPeerAssociations.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the global network exists",
				Break: peerAssocAgainst(listAssociations("global-network-07897897897897897", nil)),
				Code:  validationCode,
			},
			{
				Rule: "MaxResults is from 1 to 500",
				Break: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					_, err := f.GetTransitGatewayConnectPeerAssociations(ctx, &networkmanager.GetTransitGatewayConnectPeerAssociationsInput{GlobalNetworkId: aws.String(testNetwork), MaxResults: aws.Int32(501)})
					return err
				}),
				Code: validationCode,
			},
			{
				Rule:  "each of TransitGatewayConnectPeerArns is a Connect peer ARN of at most 500 characters",
				Break: peerAssocAgainst(listAssociations(testNetwork, []string{strings.ToUpper(testPeerArn)})),
				Code:  validationCode,
			},
			{
				Rule: "AWS lists the associations of the Connect peers TransitGatewayConnectPeerArns names, and of every Connect peer without it, across pages",
				Check: peerAssocAgainst(associate(testPeerArn, testDevice, ""), associate(testOtherPeerArn, testOtherDevice, ""),
					listAssociations(testNetwork, []string{testOtherPeerArn}, "tgw-connect-peer-04564564564564564 PENDING"),
					listAssociations(testNetwork, nil, "tgw-connect-peer-01231231231231231 PENDING", "tgw-connect-peer-04564564564564564 AVAILABLE"),
					listAssociations(testOtherNetwork, nil)),
			},
		},
		Unclear: managerErrorsUnclear + " AWS answered a global network it doesn't have with a ValidationException that names " +
			"the globalNetworkId field, and an ARN in uppercase or a Connect peer ID with ValidationException, in a run " +
			"against real AWS, and so does the fake. The page doesn't say how many associations a page holds without " +
			"MaxResults; the fake returns 2.",
	},
	"DescribeGlobalNetworks": {
		Doc: managerReference + "API_DescribeGlobalNetworks.html",
		Rules: []nativetest.Rule{
			{
				Rule: "MaxResults is from 1 to 500",
				Break: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					_, err := f.DescribeGlobalNetworks(ctx, &networkmanager.DescribeGlobalNetworksInput{MaxResults: aws.Int32(0)})
					return err
				}),
				Code: validationCode,
			},
			{
				Rule: "AWS lists every global network of the account, across pages",
				Check: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					f.store.Put(networkStoreType, "global-network-07897897897897897", map[string]any{})
					got := []string{}
					pages := networkmanager.NewDescribeGlobalNetworksPaginator(f, &networkmanager.DescribeGlobalNetworksInput{})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						for _, n := range page.GlobalNetworks {
							got = append(got, aws.ToString(n.GlobalNetworkId))
						}
					}
					if len(got) != 3 {
						return fmt.Errorf("AWS lists %v", got)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say how many global networks a page holds without MaxResults; the fake returns 2. AWS lists " +
			"global networks in every state, and the page doesn't say whether a global network AWS is deleting still answers " +
			"GetTransitGatewayConnectPeerAssociations; the handler skips one that answers as not found.",
	},
	"GetTransitGatewayRegistrations": {
		Doc: managerReference + "API_GetTransitGatewayRegistrations.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the global network exists",
				Break: peerAssocAgainst(listRegistrations("global-network-07897897897897897", nil)),
				Code:  validationCode,
			},
			{
				Rule:  "TransitGatewayArns holds at most 10 ARNs",
				Break: peerAssocAgainst(listRegistrations(testNetwork, slices.Repeat([]string{testGatewayArn}, 11))),
				Code:  validationCode,
			},
			{
				Rule:  "each of TransitGatewayArns is a transit gateway ARN of at most 500 characters",
				Break: peerAssocAgainst(listRegistrations(testNetwork, []string{"tgw-123"})),
				Code:  validationCode,
			},
			{
				Rule: "MaxResults is from 1 to 500",
				Break: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					_, err := f.GetTransitGatewayRegistrations(ctx, &networkmanager.GetTransitGatewayRegistrationsInput{GlobalNetworkId: aws.String(testNetwork), MaxResults: aws.Int32(501)})
					return err
				}),
				Code: validationCode,
			},
			{
				Rule: "a registration's state is PENDING, AVAILABLE, DELETING, DELETED, or FAILED",
				Doc:  managerReference + "API_TransitGatewayRegistrationStateReason.html",
				Check: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					register(f.store, testNetwork, testUnregisteredGatewayArn, "FAILED")
					return listRegistrations(testNetwork, []string{testUnregisteredGatewayArn}, testUnregisteredGatewayArn+" FAILED")(ctx, f)
				}),
			},
			{
				Rule: "AWS lists the registrations of the global network, of the transit gateways TransitGatewayArns names, across pages",
				Check: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					register(f.store, testNetwork, testUnregisteredGatewayArn, "PENDING")
					register(f.store, testNetwork, "arn:aws:ec2:us-east-1:123456789012:transit-gateway/tgw-0abcabcabcabcabca", "AVAILABLE")
					register(f.store, testOtherNetwork, testUnregisteredGatewayArn, "AVAILABLE")
					if err := listRegistrations(testNetwork, []string{testUnregisteredGatewayArn}, testUnregisteredGatewayArn+" PENDING")(ctx, f); err != nil {
						return err
					}
					if err := listRegistrations(testOtherNetwork, []string{testGatewayArn})(ctx, f); err != nil {
						return err
					}
					return listRegistrations(testNetwork, nil, testUnregisteredGatewayArn+" PENDING",
						"arn:aws:ec2:us-east-1:123456789012:transit-gateway/tgw-0abcabcabcabcabca AVAILABLE", testGatewayArn+" AVAILABLE")(ctx, f)
				}),
			},
		},
		Unclear: managerErrorsUnclear + " AWS answered a transit gateway without a registration in the global network with an " +
			"empty list, a global network it doesn't have with a ValidationException that names the globalNetworkId field, and " +
			"an ARN that isn't a transit gateway's with ValidationException, in a run against real AWS, and so does the fake. " +
			"The page doesn't give the error of more than 10 ARNs; the fake answers ValidationException. It doesn't say how " +
			"many registrations a page holds without MaxResults; the fake returns 2.",
	},
	"DescribeTransitGatewayAttachments": {
		Doc: "https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeTransitGatewayAttachments.html",
		Rules: []nativetest.Rule{
			{
				Rule: "AWS reports the transit gateway of each attachment, and the account that owns it",
				Check: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					out, err := f.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{testAttachment}})
					if err != nil {
						return err
					}
					if len(out.TransitGatewayAttachments) != 1 || aws.ToString(out.TransitGatewayAttachments[0].TransitGatewayId) != "tgw-01231231231231231" ||
						aws.ToString(out.TransitGatewayAttachments[0].TransitGatewayOwnerId) != "123456789012" {
						return fmt.Errorf("AWS reports %v", out.TransitGatewayAttachments)
					}
					return nil
				}),
			},
			{
				Rule: "an attachment ID EC2 doesn't have is an error",
				Break: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					_, err := f.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{"tgw-attach-00000000000000000"}})
					return err
				}),
				Code: attachmentNotFound,
			},
		},
		Unclear: "The page doesn't give the error code of an attachment ID EC2 doesn't have; AWS answered " + attachmentNotFound +
			" in a run against real AWS, and so does the fake. The handler then takes Network Manager's answer.",
	},
	"DescribeTransitGatewayConnectPeers": {
		Doc: "https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeTransitGatewayConnectPeers.html",
		Rules: []nativetest.Rule{
			{
				Rule: "AWS reports the state of each Connect peer: pending, available, deleting, or deleted",
				Check: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					f.hold(testPeerArn)
					out, err := f.DescribeTransitGatewayConnectPeers(ctx, &ec2.DescribeTransitGatewayConnectPeersInput{TransitGatewayConnectPeerIds: []string{"tgw-connect-peer-01231231231231231"}})
					if err != nil {
						return err
					}
					if len(out.TransitGatewayConnectPeers) != 1 || out.TransitGatewayConnectPeers[0].State != "pending" {
						return fmt.Errorf("AWS reports %v", out.TransitGatewayConnectPeers)
					}
					return nil
				}),
			},
			{
				Rule: "a Connect peer ID EC2 doesn't have is an error",
				Break: peerAssocAgainst(func(ctx context.Context, f *peerAssocFake) error {
					_, err := f.DescribeTransitGatewayConnectPeers(ctx, &ec2.DescribeTransitGatewayConnectPeersInput{TransitGatewayConnectPeerIds: []string{"tgw-connect-peer-00000000000000000"}})
					return err
				}),
				Code: peerNotFound,
			},
		},
		Unclear: "The page doesn't give the error code of a Connect peer ID EC2 doesn't have; AWS answered " + peerNotFound +
			" in a run against real AWS, and so does the fake. The page doesn't say whether a Connect peer of another account, " +
			"such as one whose transit gateway another account of the organization registered, is listed; the handler " +
			"then takes Network Manager's answer.",
	},
}
