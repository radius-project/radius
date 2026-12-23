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

package ec2

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// peeringTestAccount is the account that accepts, and peeringTestRequester the account that requests.
	peeringTestAccount   = "123456789012"
	peeringTestRequester = "210987654321"

	// peeringTestID and peeringTestOther are connections pending acceptance by peeringTestAccount, peeringTestOutbound
	// one peeringTestAccount requested from another account, peeringTestRejected one the accepter rejected, and
	// peeringTestMissing one AWS doesn't have.
	peeringTestID       = "pcx-0123456789abcdef0"
	peeringTestOther    = "pcx-0123456789abcdef1"
	peeringTestOutbound = "pcx-0123456789abcdef2"
	peeringTestRejected = "pcx-0123456789abcdef3"
	peeringTestMissing  = "pcx-0fedcba9876543210"

	// peeringRequestType keeps the fake's connection requests in the store, apart from the acceptances the handler
	// serves.
	peeringRequestType = "AWS::EC2::VPCPeeringConnection"

	// peeringProvisioningReads is how many describes a connection the fake accepted stays provisioning for, and
	// peeringDeletingReads how many one it deletes stays deleting for, so the handler waits for both.
	peeringProvisioningReads = 2
	peeringDeletingReads     = 2

	// peeringInvalidParameter is the code of a value AWS doesn't take, and peeringInvalidCombination of parameters
	// AWS doesn't take together.
	peeringInvalidParameter   = "InvalidParameterValue"
	peeringInvalidCombination = "InvalidParameterCombination"
)

// peeringFault returns the client fault AWS returns with the code, with HTTP status 400, as the SDK returns it.
func peeringFault(code string, message string) error {
	return &smithy.OperationError{
		ServiceID:     "EC2",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// addPeeringRequests adds the fake's connection requests to store.
func addPeeringRequests(store *awsfake.CloudControl) {
	for id, accepter := range map[string]string{peeringTestID: peeringTestAccount, peeringTestOther: peeringTestAccount, peeringTestOutbound: peeringTestRequester} {
		requester := peeringTestRequester
		if accepter == peeringTestRequester {
			requester = peeringTestAccount
		}
		addPeeringRequest(store, id, requester, accepter, string(types.VpcPeeringConnectionStateReasonCodePendingAcceptance))
	}
	addPeeringRequest(store, peeringTestRejected, peeringTestRequester, peeringTestAccount, string(types.VpcPeeringConnectionStateReasonCodeRejected))
}

// addPeeringRequest adds a connection request to store, in status.
func addPeeringRequest(store *awsfake.CloudControl, id string, requester string, accepter string, status string) {
	store.Put(peeringRequestType, id, map[string]any{
		"Status":          status,
		"Requester":       requester,
		"Accepter":        accepter,
		"RequesterVpc":    "vpc-0aaaaaaaaaaaaaaa1",
		"AccepterVpc":     "vpc-0bbbbbbbbbbbbbbb2",
		"RequesterCidr":   "10.70.0.0/16",
		"AccepterCidr":    "10.71.0.0/16",
		"RequesterRegion": testRegion,
	})
}

// peeringFake is an in-memory EC2 and STS API for VPC peering connections, which calls AWS as peeringTestAccount. It
// keeps the acceptances in an awsfake store, in the type's property format, so the suite's Cloud Control sees the same
// resources, and the requests under peeringRequestType. A request accepted whose acceptance the store no longer has
// was deleted outside Radius, and AWS describes it as deleted. It follows the rules in acceptedPeeringAPI, and where
// AWS's docs are silent it takes the side that is harder for the handler: a connection it accepts stays provisioning,
// and one it deletes stays deleting, for a few reads.
type peeringFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var (
	_ PeeringAPI = (*peeringFake)(nil)
	_ AccountAPI = (*peeringFake)(nil)
)

func newPeeringFake(store *awsfake.CloudControl) *peeringFake {
	return &peeringFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *peeringFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// status returns the status AWS describes the request with the ID as, moving a provisioning or deleting connection on
// by one read when read is true, or "" when AWS doesn't have it.
func (f *peeringFake) status(id string, read bool) string {
	request := f.store.Resource(peeringRequestType, id)
	if request == nil {
		return ""
	}
	status := awsapi.String(request, "Status")
	// The store keeps resources as JSON, so the count comes back as a float64.
	read64, _ := request["Reads"].(float64)
	reads := int(read64)
	switch status {
	case "accepted":
		if f.store.Resource(acceptedPeeringType, id) == nil {
			return string(types.VpcPeeringConnectionStateReasonCodeDeleted)
		}
		if reads >= peeringProvisioningReads {
			return string(types.VpcPeeringConnectionStateReasonCodeActive)
		}
		status = string(types.VpcPeeringConnectionStateReasonCodeProvisioning)
	case string(types.VpcPeeringConnectionStateReasonCodeDeleting):
		if reads >= peeringDeletingReads {
			request["Status"] = string(types.VpcPeeringConnectionStateReasonCodeDeleted)
			f.store.Put(peeringRequestType, id, request)
			return string(types.VpcPeeringConnectionStateReasonCodeDeleted)
		}
	}
	if read {
		request["Reads"] = reads + 1
		f.store.Put(peeringRequestType, id, request)
	}
	return status
}

// peeringLive reports whether status is one of a connection the accepter accepted.
func peeringLive(status string) bool {
	return status == string(types.VpcPeeringConnectionStateReasonCodeProvisioning) || status == string(types.VpcPeeringConnectionStateReasonCodeActive)
}

// connection returns the request with the ID as DescribeVpcPeeringConnections does, moving its status on by one read
// when read is true.
func (f *peeringFake) connection(id string, read bool) types.VpcPeeringConnection {
	request := f.store.Resource(peeringRequestType, id)
	status := f.status(id, read)
	c := types.VpcPeeringConnection{
		VpcPeeringConnectionId: aws.String(id),
		Status:                 &types.VpcPeeringConnectionStateReason{Code: types.VpcPeeringConnectionStateReasonCode(status), Message: aws.String(status)},
		RequesterVpcInfo: &types.VpcPeeringConnectionVpcInfo{
			OwnerId:   aws.String(awsapi.String(request, "Requester")),
			VpcId:     aws.String(awsapi.String(request, "RequesterVpc")),
			CidrBlock: aws.String(awsapi.String(request, "RequesterCidr")),
			Region:    aws.String(awsapi.String(request, "RequesterRegion")),
		},
		AccepterVpcInfo: &types.VpcPeeringConnectionVpcInfo{
			OwnerId:   aws.String(awsapi.String(request, "Accepter")),
			VpcId:     aws.String(awsapi.String(request, "AccepterVpc")),
			CidrBlock: aws.String(awsapi.String(request, "AccepterCidr")),
			Region:    aws.String(testRegion),
		},
	}
	// AWS reports the options only of a connection the accepter accepted.
	if acceptance := f.store.Resource(acceptedPeeringType, id); acceptance != nil && peeringLive(status) {
		options, _ := acceptance["AccepterPeeringConnectionOptions"].(map[string]any)
		dns, _ := options["AllowDnsResolutionFromRemoteVpc"].(bool)
		c.AccepterVpcInfo.PeeringOptions = &types.VpcPeeringConnectionOptionsDescription{
			AllowDnsResolutionFromRemoteVpc:            aws.Bool(dns),
			AllowEgressFromLocalClassicLinkToRemoteVpc: aws.Bool(false),
			AllowEgressFromLocalVpcToRemoteClassicLink: aws.Bool(false),
		}
	}
	return c
}

// peeringMissing is AWS's answer to a call that names a connection it doesn't have.
func peeringMissing(id string) error {
	return peeringFault(peeringNotFound, fmt.Sprintf("The vpcPeeringConnection ID '%s' does not exist", id))
}

// request checks the ID of a call that names one connection, and returns the request.
func (f *peeringFake) request(id *string) (map[string]any, error) {
	if id == nil || !strings.HasPrefix(*id, "pcx-") {
		return nil, peeringFault("InvalidVpcPeeringConnectionId.Malformed", fmt.Sprintf("Invalid id: %q (expecting \"pcx-...\")", aws.ToString(id)))
	}
	request := f.store.Resource(peeringRequestType, strings.ToLower(*id))
	if request == nil {
		return nil, peeringMissing(*id)
	}
	return request, nil
}

func (f *peeringFake) AcceptVpcPeeringConnection(ctx context.Context, in *awsec2.AcceptVpcPeeringConnectionInput, _ ...func(*awsec2.Options)) (*awsec2.AcceptVpcPeeringConnectionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptVpcPeeringConnection"); err != nil {
		return nil, err
	}
	request, err := f.request(in.VpcPeeringConnectionId)
	if err != nil {
		return nil, err
	}
	id := strings.ToLower(*in.VpcPeeringConnectionId)
	if request["Accepter"] != peeringTestAccount {
		return nil, peeringFault(peeringNotPermitted, "User "+peeringTestAccount+" cannot accept peering "+id)
	}
	status := f.status(id, false)
	switch {
	case peeringLive(status):
		// Accepting a connection AWS already accepted changes nothing.
	case status == string(types.VpcPeeringConnectionStateReasonCodePendingAcceptance):
		request["Status"] = "accepted"
		request["Reads"] = 0
		f.store.Put(peeringRequestType, id, request)
		f.store.Put(acceptedPeeringType, id, map[string]any{"VpcPeeringConnectionId": id})
	default:
		return nil, peeringFault(peeringState, fmt.Sprintf("Invalid state transition for %s, attempted to transition from %s to provisioning", id, status))
	}
	c := f.connection(id, false)
	return &awsec2.AcceptVpcPeeringConnectionOutput{VpcPeeringConnection: &c}, nil
}

func (f *peeringFake) ModifyVpcPeeringConnectionOptions(ctx context.Context, in *awsec2.ModifyVpcPeeringConnectionOptionsInput, _ ...func(*awsec2.Options)) (*awsec2.ModifyVpcPeeringConnectionOptionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ModifyVpcPeeringConnectionOptions"); err != nil {
		return nil, err
	}
	request, err := f.request(in.VpcPeeringConnectionId)
	if err != nil {
		return nil, err
	}
	id := strings.ToLower(*in.VpcPeeringConnectionId)
	if in.AccepterPeeringConnectionOptions == nil && in.RequesterPeeringConnectionOptions == nil {
		return nil, peeringFault("MissingParameter", "The request must contain the parameter AccepterPeeringConnectionOptions or RequesterPeeringConnectionOptions")
	}
	// AWS's guide asks for an active connection. AWS took the options of a connection within one Region while it was
	// provisioning, but refused them for a connection between Regions, so the fake refuses them until it is active.
	if f.status(id, false) != string(types.VpcPeeringConnectionStateReasonCodeActive) {
		return nil, peeringFault(peeringNotPermitted, "Peering "+id+" is not active. Peering options can be added only to active peerings.")
	}
	if in.AccepterPeeringConnectionOptions != nil && request["Accepter"] != peeringTestAccount ||
		in.RequesterPeeringConnectionOptions != nil && request["Requester"] != peeringTestAccount {
		return nil, peeringFault(peeringNotPermitted, "User "+peeringTestAccount+" cannot modify the options of the other side of peering "+id)
	}
	out := &awsec2.ModifyVpcPeeringConnectionOptionsOutput{}
	if o := in.AccepterPeeringConnectionOptions; o != nil {
		acceptance := f.store.Resource(acceptedPeeringType, id)
		options, _ := acceptance["AccepterPeeringConnectionOptions"].(map[string]any)
		if options == nil {
			options = map[string]any{"AllowDnsResolutionFromRemoteVpc": false}
		}
		if o.AllowDnsResolutionFromRemoteVpc != nil {
			options["AllowDnsResolutionFromRemoteVpc"] = *o.AllowDnsResolutionFromRemoteVpc
		}
		dns := options["AllowDnsResolutionFromRemoteVpc"].(bool)
		acceptance["AccepterPeeringConnectionOptions"] = options
		f.store.Put(acceptedPeeringType, id, acceptance)
		out.AccepterPeeringConnectionOptions = &types.PeeringConnectionOptions{AllowDnsResolutionFromRemoteVpc: aws.Bool(dns)}
	}
	return out, nil
}

func (f *peeringFake) DeleteVpcPeeringConnection(ctx context.Context, in *awsec2.DeleteVpcPeeringConnectionInput, _ ...func(*awsec2.Options)) (*awsec2.DeleteVpcPeeringConnectionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteVpcPeeringConnection"); err != nil {
		return nil, err
	}
	request, err := f.request(in.VpcPeeringConnectionId)
	if err != nil {
		return nil, err
	}
	id := strings.ToLower(*in.VpcPeeringConnectionId)
	switch status := f.status(id, false); status {
	case string(types.VpcPeeringConnectionStateReasonCodeDeleting), string(types.VpcPeeringConnectionStateReasonCodeDeleted):
		// Deleting a deleted connection changes nothing.
	case string(types.VpcPeeringConnectionStateReasonCodeProvisioning), string(types.VpcPeeringConnectionStateReasonCodeActive):
		request["Status"] = string(types.VpcPeeringConnectionStateReasonCodeDeleting)
		request["Reads"] = 0
		f.store.Put(peeringRequestType, id, request)
		f.store.Remove(acceptedPeeringType, id)
	default:
		return nil, peeringFault(peeringState, fmt.Sprintf("Invalid state transition for %s, attempted to transition from %s to deleting", id, status))
	}
	return &awsec2.DeleteVpcPeeringConnectionOutput{Return: aws.Bool(true)}, nil
}

// peeringFilters are the filters of DescribeVpcPeeringConnections the fake supports, by name, each giving the value
// of a connection it matches.
var peeringFilters = map[string]func(c types.VpcPeeringConnection) string{
	"status-code":                func(c types.VpcPeeringConnection) string { return string(c.Status.Code) },
	"accepter-vpc-info.owner-id": func(c types.VpcPeeringConnection) string { return aws.ToString(c.AccepterVpcInfo.OwnerId) },
	"requester-vpc-info.owner-id": func(c types.VpcPeeringConnection) string {
		return aws.ToString(c.RequesterVpcInfo.OwnerId)
	},
}

func (f *peeringFake) DescribeVpcPeeringConnections(ctx context.Context, in *awsec2.DescribeVpcPeeringConnectionsInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeVpcPeeringConnectionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeVpcPeeringConnections"); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && len(in.VpcPeeringConnectionIds) > 0 {
		return nil, peeringFault(peeringInvalidCombination, "The parameter vpcPeeringConnectionsSet cannot be used with the parameter maxResults")
	}
	if in.MaxResults != nil && (*in.MaxResults < 5 || *in.MaxResults > 1000) {
		return nil, peeringFault(peeringInvalidParameter, "Value for parameter maxResults is invalid. Expecting a value between 5 and 1000.")
	}
	ids := f.store.List(peeringRequestType)
	slices.Sort(ids)
	if len(in.VpcPeeringConnectionIds) > 0 {
		for _, id := range in.VpcPeeringConnectionIds {
			if _, err := f.request(aws.String(id)); err != nil {
				return nil, err
			}
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(in.VpcPeeringConnectionIds, id) })
	}
	// AWS can answer a describe with an empty page and a NextToken, as its pagination guide warns, so the fake answers
	// the first call that way whenever it has something to list, before it reads anything.
	if in.NextToken == nil && len(ids) > 0 {
		return &awsec2.DescribeVpcPeeringConnectionsOutput{NextToken: aws.String("0")}, nil
	}
	matched := []types.VpcPeeringConnection{}
	for _, id := range ids {
		c := f.connection(id, true)
		matches := true
		for _, filter := range in.Filters {
			value, ok := peeringFilters[aws.ToString(filter.Name)]
			if !ok {
				return nil, peeringFault(peeringInvalidParameter, "The filter '"+aws.ToString(filter.Name)+"' is invalid")
			}
			matches = matches && slices.Contains(filter.Values, value(c))
		}
		if matches {
			matched = append(matched, c)
		}
	}
	limit := len(matched)
	if in.MaxResults != nil {
		limit = int(*in.MaxResults)
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil {
			return nil, peeringFault(peeringInvalidParameter, "invalid NextToken")
		}
	}
	out := &awsec2.DescribeVpcPeeringConnectionsOutput{}
	for i := start; i < len(matched) && i < start+limit; i++ {
		out.VpcPeeringConnections = append(out.VpcPeeringConnections, matched[i])
	}
	if start+limit < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
}

// GetCallerIdentity returns peeringTestAccount, as STS does for the caller.
func (f *peeringFake) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(peeringTestAccount)}, nil
}
