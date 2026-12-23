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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// endpointTestService is an endpoint service of the account that requires acceptance, and endpointTestMissingService
	// one AWS doesn't have.
	endpointTestService        = "vpce-svc-0123456789abcdef0"
	endpointTestMissingService = "vpce-svc-0fedcba9876543210"

	// endpointTestID and endpointTestOther are endpoints of another account whose connections to endpointTestService
	// are pending acceptance, endpointTestRejected one the service owner rejected a while ago, endpointTestDeleting one
	// the requester is deleting, and endpointTestDeleted one the requester deleted, which AWS no longer has.
	endpointTestID       = "vpce-0123456789abcdef0"
	endpointTestOther    = "vpce-0123456789abcdef1"
	endpointTestRejected = "vpce-0123456789abcdef2"
	endpointTestDeleting = "vpce-0123456789abcdef3"
	endpointTestDeleted  = "vpce-0fedcba9876543210"

	// endpointTestOwner is the account of the endpoints.
	endpointTestOwner = peeringTestRequester

	// endpointRequestType keeps the fake's connections in the store, apart from the acceptances the handler serves.
	endpointRequestType = "AWS::EC2::VPCEndpointConnectionRequest"

	// endpointPendingReads is how many describes a connection the fake accepted stays pending for, and
	// endpointBusyAccepts how many accepts the fake answers as busy after it rejects a connection, so the handler waits
	// for both.
	endpointPendingReads = 2
	endpointBusyAccepts  = 1

	// endpointAcceptedState is the state the fake keeps for a connection it accepted, which it describes as pending,
	// then available. The others are as AWS describes them.
	endpointAcceptedState = "accepted"
	endpointPendingAccept = "pendingAcceptance"
	endpointRejectedState = "rejected"
	endpointDeletingState = "deleting"
	endpointFailedState   = "failed"

	// endpointMalformedService and endpointMalformed are the codes of IDs not in AWS's form, and endpointInvalidFilter
	// of a filter AWS doesn't have.
	endpointMalformedService = "InvalidVpcEndpointServiceId.Malformed"
	endpointMalformed        = "InvalidVpcEndpointId.Malformed"
	endpointInvalidFilter    = "InvalidFilter"
)

var (
	// endpointServiceForm and endpointForm are the forms AWS takes for the IDs: lowercase letters and digits after the
	// prefix.
	endpointServiceForm = regexp.MustCompile(`^vpce-svc-[0-9a-z]+$`)
	endpointForm        = regexp.MustCompile(`^vpce-[0-9a-z]+$`)
)

// addEndpointConnections adds the fake's connections to store.
func addEndpointConnections(store *awsfake.CloudControl) {
	for endpoint, state := range map[string]string{
		endpointTestID:       endpointPendingAccept,
		endpointTestOther:    endpointPendingAccept,
		endpointTestRejected: endpointRejectedState,
		endpointTestDeleting: endpointDeletingState,
	} {
		addEndpointConnection(store, endpoint, state)
	}
}

// addEndpointConnection adds the connection of endpoint to endpointTestService to store, in state.
func addEndpointConnection(store *awsfake.CloudControl, endpoint string, state string) {
	store.Put(endpointRequestType, endpointTestService+"|"+endpoint, map[string]any{
		"Status":       state,
		"Owner":        endpointTestOwner,
		"ConnectionId": "vpce-con-" + strings.TrimPrefix(endpoint, "vpce-"),
	})
}

// endpointFake is an in-memory EC2 API for VPC endpoint connections, which calls AWS as the owner of
// endpointTestService. It keeps the acceptances in an awsfake store, in the type's property format, so the suite's
// Cloud Control sees the same resources, and the connections under endpointRequestType. A connection accepted whose
// acceptance the store no longer has was rejected outside Radius. It follows the rules in acceptedEndpointConnAPI, and
// where AWS's docs are silent it takes the side that is harder for the handler: a connection it accepts stays pending
// for a few reads, and an endpoint it rejects stays busy for the next accept.
type endpointFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var _ EndpointConnectionAPI = (*endpointFake)(nil)

func newEndpointFake(store *awsfake.CloudControl) *endpointFake {
	return &endpointFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *endpointFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// hold keeps the endpoint of the connection with the identifier busy, so AWS answers every accept of it as busy, until
// the returned function frees it.
func (f *endpointFake) hold(identifier string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setField(identifier, "Held", true)
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.setField(identifier, "Held", false)
	}
}

// setField sets a field of the connection with the identifier.
func (f *endpointFake) setField(identifier string, name string, value any) {
	request := f.store.Resource(endpointRequestType, identifier)
	if request == nil {
		return
	}
	request[name] = value
	f.store.Put(endpointRequestType, identifier, request)
}

// state returns the state AWS describes the connection with the identifier in, moving a pending connection on by one
// read when read is true, or "" when AWS doesn't have it.
func (f *endpointFake) state(identifier string, read bool) string {
	request := f.store.Resource(endpointRequestType, identifier)
	if request == nil {
		return ""
	}
	status := awsapi.String(request, "Status")
	if status != endpointAcceptedState {
		return status
	}
	if f.store.Resource(acceptedEndpointConnType, identifier) == nil {
		return endpointRejectedState
	}
	// The store keeps resources as JSON, so the count comes back as a float64.
	read64, _ := request["Reads"].(float64)
	reads := int(read64)
	if read {
		f.setField(identifier, "Reads", reads+1)
	}
	if reads >= endpointPendingReads {
		return "available"
	}
	return "pending"
}

// endpointItem returns the error AWS reports for one endpoint of a call.
func endpointItem(endpoint string, code string, message string) types.UnsuccessfulItem {
	return types.UnsuccessfulItem{ResourceId: aws.String(endpoint), Error: &types.UnsuccessfulItemError{Code: aws.String(code), Message: aws.String(message)}}
}

// endpointMissing is the error AWS reports for an endpoint that doesn't connect to the service.
func endpointMissing(endpoint string) types.UnsuccessfulItem {
	return endpointItem(endpoint, endpointNotFound, fmt.Sprintf("The VpcEndpointId '%s' does not exist", endpoint))
}

// checkEndpointCall checks the IDs of a call that names a service and endpoints.
func checkEndpointCall(service *string, endpoints []string) error {
	const lowercase = "the Id may only contain lowercase alphanumeric characters"
	if service == nil || !endpointServiceForm.MatchString(*service) {
		return tgwFault(endpointMalformedService, fmt.Sprintf("Invalid Id: '%s' (expecting 'vpce-svc-...; %s and two dashes')", aws.ToString(service), lowercase))
	}
	for _, endpoint := range endpoints {
		if !endpointForm.MatchString(endpoint) {
			return tgwFault(endpointMalformed, fmt.Sprintf("Invalid Id: '%s' (expecting 'vpce-...; %s and a single dash')", endpoint, lowercase))
		}
	}
	if *service != endpointTestService {
		return tgwFault(endpointServiceNotFound, fmt.Sprintf("The VpcEndpointService Id '%s' does not exist", *service))
	}
	return nil
}

func (f *endpointFake) AcceptVpcEndpointConnections(ctx context.Context, in *awsec2.AcceptVpcEndpointConnectionsInput, _ ...func(*awsec2.Options)) (*awsec2.AcceptVpcEndpointConnectionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptVpcEndpointConnections"); err != nil {
		return nil, err
	}
	if err := checkEndpointCall(in.ServiceId, in.VpcEndpointIds); err != nil {
		return nil, err
	}
	out := &awsec2.AcceptVpcEndpointConnectionsOutput{Unsuccessful: []types.UnsuccessfulItem{}}
	for _, endpoint := range in.VpcEndpointIds {
		identifier := *in.ServiceId + "|" + endpoint
		request := f.store.Resource(endpointRequestType, identifier)
		if request == nil {
			out.Unsuccessful = append(out.Unsuccessful, endpointMissing(endpoint))
			continue
		}
		busy, _ := request["Busy"].(float64)
		switch state := f.state(identifier, false); {
		case request["Held"] == true || state == endpointRejectedState && busy > 0:
			f.setField(identifier, "Busy", max(busy-1, 0))
			out.Unsuccessful = append(out.Unsuccessful, endpointItem(endpoint, endpointBusy,
				fmt.Sprintf("Cannot modify VPC Endpoint %s at this time because there is an %s going on", endpoint, endpointBusyMessage)))
		case state == endpointPendingAccept || state == endpointRejectedState:
			f.setField(identifier, "Status", endpointAcceptedState)
			f.setField(identifier, "Reads", 0)
			f.store.Put(acceptedEndpointConnType, identifier, map[string]any{"ServiceId": *in.ServiceId, "VpcEndpointId": endpoint})
		case state == endpointFailedState:
			out.Unsuccessful = append(out.Unsuccessful, endpointItem(endpoint, endpointBusy, "Cannot accept VPC Endpoint "+endpoint+" in state failed"))
		default:
			// Accepting an accepted connection, or one the requester is deleting, changes nothing.
		}
	}
	return out, nil
}

func (f *endpointFake) RejectVpcEndpointConnections(ctx context.Context, in *awsec2.RejectVpcEndpointConnectionsInput, _ ...func(*awsec2.Options)) (*awsec2.RejectVpcEndpointConnectionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RejectVpcEndpointConnections"); err != nil {
		return nil, err
	}
	if err := checkEndpointCall(in.ServiceId, in.VpcEndpointIds); err != nil {
		return nil, err
	}
	out := &awsec2.RejectVpcEndpointConnectionsOutput{Unsuccessful: []types.UnsuccessfulItem{}}
	for _, endpoint := range in.VpcEndpointIds {
		identifier := *in.ServiceId + "|" + endpoint
		if f.store.Resource(endpointRequestType, identifier) == nil {
			out.Unsuccessful = append(out.Unsuccessful, endpointMissing(endpoint))
			continue
		}
		if state := f.state(identifier, false); state == endpointDeletingState || state == endpointRejectedState {
			// Rejecting a rejected connection, or one the requester is deleting, changes nothing.
			continue
		}
		f.setField(identifier, "Status", endpointRejectedState)
		f.setField(identifier, "Busy", endpointBusyAccepts)
		f.store.Remove(acceptedEndpointConnType, identifier)
	}
	return out, nil
}

// connection returns the connection with the identifier as DescribeVpcEndpointConnections does, moving its state on
// by one read when read is true.
func (f *endpointFake) connection(identifier string, read bool) types.VpcEndpointConnection {
	request := f.store.Resource(endpointRequestType, identifier)
	service, endpoint, _ := strings.Cut(identifier, "|")
	return types.VpcEndpointConnection{
		ServiceId:               aws.String(service),
		VpcEndpointId:           aws.String(endpoint),
		VpcEndpointOwner:        aws.String(awsapi.String(request, "Owner")),
		VpcEndpointConnectionId: aws.String(awsapi.String(request, "ConnectionId")),
		VpcEndpointState:        types.State(f.state(identifier, read)),
	}
}

// endpointFilters are the filters of DescribeVpcEndpointConnections the fake supports.
var endpointFilters = map[string]func(types.VpcEndpointConnection) string{
	"service-id":         func(c types.VpcEndpointConnection) string { return aws.ToString(c.ServiceId) },
	"vpc-endpoint-id":    func(c types.VpcEndpointConnection) string { return aws.ToString(c.VpcEndpointId) },
	"vpc-endpoint-owner": func(c types.VpcEndpointConnection) string { return aws.ToString(c.VpcEndpointOwner) },
	"vpc-endpoint-state": func(c types.VpcEndpointConnection) string { return string(c.VpcEndpointState) },
}

func (f *endpointFake) DescribeVpcEndpointConnections(ctx context.Context, in *awsec2.DescribeVpcEndpointConnectionsInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeVpcEndpointConnectionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeVpcEndpointConnections"); err != nil {
		return nil, err
	}
	for _, filter := range in.Filters {
		if _, ok := endpointFilters[aws.ToString(filter.Name)]; !ok {
			return nil, tgwFault(endpointInvalidFilter, fmt.Sprintf("The filter '%s' is invalid", aws.ToString(filter.Name)))
		}
	}
	identifiers := f.store.List(endpointRequestType)
	slices.Sort(identifiers)
	// AWS can answer a describe with an empty page and a NextToken, as its pagination guide warns, so the fake answers
	// the first call that way whenever it has something to list, before it reads anything.
	if in.NextToken == nil && len(identifiers) > 0 {
		return &awsec2.DescribeVpcEndpointConnectionsOutput{NextToken: aws.String("0")}, nil
	}
	matched := []types.VpcEndpointConnection{}
	for _, identifier := range identifiers {
		c := f.connection(identifier, true)
		matches := true
		for _, filter := range in.Filters {
			matches = matches && slices.Contains(filter.Values, endpointFilters[aws.ToString(filter.Name)](c))
		}
		if matches {
			matched = append(matched, c)
		}
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil {
			return nil, tgwFault("InvalidNextToken", "invalid NextToken")
		}
	}
	end := len(matched)
	if in.MaxResults != nil {
		end = min(start+int(*in.MaxResults), len(matched))
	}
	out := &awsec2.DescribeVpcEndpointConnectionsOutput{VpcEndpointConnections: matched[start:end]}
	if end < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}
