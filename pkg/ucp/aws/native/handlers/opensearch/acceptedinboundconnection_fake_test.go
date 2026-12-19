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

package opensearch

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// inboundTestID and inboundTestOther are connections from the other account's domains to connAccount's archive,
	// pending acceptance. inboundTestOutbound is a connection from connAccount's logs to the other account's shared,
	// which connAccount requested. inboundTestRejected is one connAccount rejected, and inboundTestMissing one AWS
	// doesn't have.
	inboundTestID       = "cc-11111111-1111-4111-8111-111111111111"
	inboundTestOther    = "cc-22222222-2222-4222-8222-222222222222"
	inboundTestOutbound = "cc-33333333-3333-4333-8333-333333333333"
	inboundTestRejected = "cc-44444444-4444-4444-8444-444444444444"
	inboundTestMissing  = "cc-00000000-0000-4000-8000-000000000000"

	// inboundRequestType keeps the fake's connection requests in the store, as the source domain's owner made them,
	// apart from the acceptances the handler serves.
	inboundRequestType = outboundConnectionType

	// inboundSettleReads is how many describes a connection stays in a status AWS moves on from on its own, such as
	// PROVISIONING, so the handler waits for it.
	inboundSettleReads = 2

	// inboundPageSize is how many connections a page has. AWS doesn't document its page size.
	inboundPageSize = 2

	// inboundInvalid is the code AWS answered a value outside a call's documented constraints with in live runs, such
	// as an uppercase ConnectionId, and an unknown filter.
	inboundInvalid = "ValidationException"
)

// inboundFault returns the client fault AWS returns with the code, with the HTTP status AWS answers it with, as the SDK
// returns it.
func inboundFault(code string, format string, args ...any) error {
	status := http.StatusBadRequest
	if code == inboundNotFound {
		status = http.StatusNotFound
	}
	return &smithy.OperationError{
		ServiceID:     "OpenSearch",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: fmt.Sprintf(format, args...), Fault: smithy.FaultClient},
		},
	}
}

// addInboundRequests adds the fake's connection requests to store.
func addInboundRequests(store *awsfake.CloudControl) {
	pending := string(types.InboundConnectionStatusCodePendingAcceptance)
	addInboundRequest(store, inboundTestID, connDomainProperty("shared", connOtherAccount, connRegion), connDomainProperty("archive", connAccount, connRegion), pending)
	addInboundRequest(store, inboundTestOther, connDomainProperty("shared2", connOtherAccount, connRegion), connDomainProperty("archive", connAccount, connRegion), pending)
	addInboundRequest(store, inboundTestOutbound, connDomainProperty("logs", connAccount, connRegion), connDomainProperty("shared", connOtherAccount, connRegion), pending)
	addInboundRequest(store, inboundTestRejected, connDomainProperty("shared2", connOtherAccount, connRegion), connDomainProperty("metrics", connAccount, connRegion), string(types.InboundConnectionStatusCodeRejected))
}

// addInboundRequest adds a connection request from the source domain to the destination domain to store, in status.
func addInboundRequest(store *awsfake.CloudControl, id string, source map[string]any, destination map[string]any, status string) {
	store.Put(inboundRequestType, id, map[string]any{
		"ConnectionId":     id,
		"ConnectionAlias":  "search",
		"ConnectionMode":   string(types.ConnectionModeDirect),
		"LocalDomainInfo":  source,
		"RemoteDomainInfo": destination,
		"Status":           status,
	})
}

// inboundFake is an in-memory Amazon OpenSearch Service and STS API for inbound connections, which calls AWS as
// connAccount. It keeps the acceptances in an awsfake store, in the type's property format, so the suite's Cloud
// Control sees the same resources, and the requests under inboundRequestType. A request accepted whose acceptance the
// store no longer has was deleted outside Radius, and AWS describes it as DELETED. It follows the rules in
// acceptedInboundAPI, and where AWS's docs are silent it takes the side that is harder for the handler: it lists
// connections the account requested as well, a connection it accepts is APPROVED, then PROVISIONING, for a few reads
// each, one it deletes stays DELETING for a few reads, and it refuses a delete of a connection in any status but ACTIVE
// and DELETED.
type inboundFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var (
	_ InboundConnectionAPI = (*inboundFake)(nil)
	_ ConnectionAccountAPI = (*inboundFake)(nil)
)

func newInboundFake(store *awsfake.CloudControl) *inboundFake {
	return &inboundFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *inboundFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// inboundAccepting are the statuses an accepted connection goes through, in order, before ACTIVE.
var inboundAccepting = []string{string(types.InboundConnectionStatusCodeApproved), string(types.InboundConnectionStatusCodeProvisioning)}

// status returns the status AWS describes the request with the ID as, moving a settling connection on by one read when
// read is true, or "" when AWS doesn't have it.
func (f *inboundFake) status(id string, read bool) string {
	request := f.store.Resource(inboundRequestType, id)
	if request == nil {
		return ""
	}
	status := awsapi.String(request, "Status")
	// The store keeps resources as JSON, so the count comes back as a float64.
	read64, _ := request["Reads"].(float64)
	reads := int(read64)
	next := map[string]string{
		string(types.InboundConnectionStatusCodeApproved):     string(types.InboundConnectionStatusCodeProvisioning),
		string(types.InboundConnectionStatusCodeProvisioning): string(types.InboundConnectionStatusCodeActive),
		string(types.InboundConnectionStatusCodeRejecting):    string(types.InboundConnectionStatusCodeRejected),
		string(types.InboundConnectionStatusCodeDeleting):     string(types.InboundConnectionStatusCodeDeleted),
	}
	if (slices.Contains(inboundAccepting, status) || status == string(types.InboundConnectionStatusCodeActive)) && f.store.Resource(acceptedInboundType, id) == nil {
		return string(types.InboundConnectionStatusCodeDeleted)
	}
	if to, moves := next[status]; moves && reads >= inboundSettleReads {
		request["Status"], request["Reads"] = to, 0
		f.store.Put(inboundRequestType, id, request)
		return to
	}
	if read {
		request["Reads"] = reads + 1
		f.store.Put(inboundRequestType, id, request)
	}
	return status
}

// connection returns the request with the ID as DescribeInboundConnections does, moving its status on by one read when
// read is true.
func (f *inboundFake) connection(id string, read bool) types.InboundConnection {
	request := f.store.Resource(inboundRequestType, id)
	c := types.InboundConnection{}
	if err := awsapi.Decode(awsapi.Without(request, "Status", "Reads", "ConnectionAlias", "ConnectionProperties"), &c); err != nil {
		panic(err)
	}
	c.ConnectionStatus = &types.InboundConnectionStatus{StatusCode: types.InboundConnectionStatusCode(f.status(id, read))}
	return c
}

// inboundDestination returns the destination domain of the request, by connDomainKey, or "" when another account
// owns it.
func inboundDestination(request map[string]any) string {
	owner, region, name := connDomainValues(request, "RemoteDomainInfo")
	if owner != connAccount {
		return ""
	}
	return connDomainKey(owner, region, name)
}

// request checks the ID of a call that names one connection, and returns the request when its destination domain is
// connAccount's.
func (f *inboundFake) request(id *string) (map[string]any, error) {
	s := aws.ToString(id)
	if len(s) < 10 || len(s) > 256 || !connectionIDPattern.MatchString(s) {
		return nil, inboundFault(inboundInvalid, "1 validation error detected: Value '%s' at 'connectionId' failed to satisfy constraint: Member must satisfy regular expression pattern: [a-z][a-z0-9\\-]+", s)
	}
	request := f.store.Resource(inboundRequestType, s)
	if request == nil || inboundDestination(request) == "" {
		return nil, inboundFault(inboundNotFound, "Connection ID %s does not exist", s)
	}
	return request, nil
}

// inboundStateFault is AWS's answer to a call it can't make in the connection's status, as live runs showed.
func inboundStateFault(id string, status string) error {
	return inboundFault(inboundRefused, "Connection %s existing status is %s, unable to make necessary change", id, status)
}

func (f *inboundFake) AcceptInboundConnection(ctx context.Context, in *opensearch.AcceptInboundConnectionInput, _ ...func(*opensearch.Options)) (*opensearch.AcceptInboundConnectionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptInboundConnection"); err != nil {
		return nil, err
	}
	request, err := f.request(in.ConnectionId)
	if err != nil {
		return nil, err
	}
	id := *in.ConnectionId
	switch status := f.status(id, false); status {
	case string(types.InboundConnectionStatusCodeActive):
		// Accepting an active connection changes nothing.
		c := f.connection(id, false)
		return &opensearch.AcceptInboundConnectionOutput{Connection: &c}, nil
	case string(types.InboundConnectionStatusCodePendingAcceptance):
	default:
		return nil, inboundStateFault(id, status)
	}
	request["Status"], request["Reads"] = string(types.InboundConnectionStatusCodeApproved), 0
	f.store.Put(inboundRequestType, id, request)
	f.store.Put(acceptedInboundType, id, map[string]any{"ConnectionId": id})
	c := f.connection(id, false)
	return &opensearch.AcceptInboundConnectionOutput{Connection: &c}, nil
}

func (f *inboundFake) DeleteInboundConnection(ctx context.Context, in *opensearch.DeleteInboundConnectionInput, _ ...func(*opensearch.Options)) (*opensearch.DeleteInboundConnectionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteInboundConnection"); err != nil {
		return nil, err
	}
	request, err := f.request(in.ConnectionId)
	if err != nil {
		return nil, err
	}
	id := *in.ConnectionId
	switch status := f.status(id, false); status {
	case string(types.InboundConnectionStatusCodeDeleted):
		// Deleting a deleted connection changes nothing.
		c := f.connection(id, false)
		return &opensearch.DeleteInboundConnectionOutput{Connection: &c}, nil
	case string(types.InboundConnectionStatusCodeActive):
	default:
		return nil, inboundStateFault(id, status)
	}
	request["Status"], request["Reads"] = string(types.InboundConnectionStatusCodeDeleting), 0
	f.store.Put(inboundRequestType, id, request)
	f.store.Remove(acceptedInboundType, id)
	c := f.connection(id, false)
	return &opensearch.DeleteInboundConnectionOutput{Connection: &c}, nil
}

func (f *inboundFake) DescribeInboundConnections(ctx context.Context, in *opensearch.DescribeInboundConnectionsInput, _ ...func(*opensearch.Options)) (*opensearch.DescribeInboundConnectionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeInboundConnections"); err != nil {
		return nil, err
	}
	if in.MaxResults > 100 {
		return nil, inboundFault(inboundInvalid, "1 validation error detected: Value '%d' at 'maxResults' failed to satisfy constraint: Member must have value less than or equal to 100", in.MaxResults)
	}
	ids := f.store.List(inboundRequestType)
	slices.Sort(ids)
	for _, filter := range in.Filters {
		if aws.ToString(filter.Name) != inboundIDFilter {
			return nil, inboundFault(inboundInvalid, "Invalid input filters provided")
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(filter.Values, id) })
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil || start <= 0 || start >= len(ids) {
			return nil, inboundFault("InvalidPaginationTokenException", "the token %q isn't one AWS returned", aws.ToString(in.NextToken))
		}
	}
	size := inboundPageSize
	if in.MaxResults > 0 {
		size = int(in.MaxResults)
	}
	end := min(start+size, len(ids))
	out := &opensearch.DescribeInboundConnectionsOutput{Connections: []types.InboundConnection{}}
	for _, id := range ids[start:end] {
		out.Connections = append(out.Connections, f.connection(id, true))
	}
	if end < len(ids) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

// GetCallerIdentity returns connAccount, as STS does for the caller.
func (f *inboundFake) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(connAccount)}, nil
}
