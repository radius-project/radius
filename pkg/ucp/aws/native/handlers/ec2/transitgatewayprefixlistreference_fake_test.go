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
	// referenceTestTable is a route table of the transit gateway referenceTestGateway, and referenceTestOtherTable one
	// of another gateway. referenceTestList and referenceTestOtherList are prefix lists, and referenceTestAttachment and
	// referenceTestOtherAttachment attachments of referenceTestGateway. referenceTestForeignAttachment is an attachment
	// of the other gateway.
	referenceTestGateway           = "tgw-0123456789abcdef0"
	referenceTestTable             = "tgw-rtb-0123456789abcdef0"
	referenceTestOtherTable        = "tgw-rtb-0fedcba9876543210"
	referenceTestList              = "pl-0123456789abcdef0"
	referenceTestOtherList         = "pl-0fedcba9876543210"
	referenceTestAttachment        = "tgw-attach-0123456789abcdef0"
	referenceTestOtherAttachment   = "tgw-attach-0123456789abcdef1"
	referenceTestForeignAttachment = "tgw-attach-0fedcba9876543210"

	// gatewayTableStoreType, prefixListStoreType, and gatewayAttachmentStoreType keep the fake's route tables, prefix
	// lists, and attachments, apart from the references the handler serves.
	gatewayTableStoreType      = "fake::AWS::EC2::TransitGatewayRouteTable"
	prefixListStoreType        = "fake::AWS::EC2::PrefixList"
	gatewayAttachmentStoreType = "fake::AWS::EC2::TransitGatewayAttachment"

	// referenceStateReads is how many reads show a reference pending after a create, modifying after a modify, or
	// deleting after a delete.
	referenceStateReads = 1

	// referenceOtherGatewayCode is the code AWS answers an attachment of another transit gateway with.
	referenceOtherGatewayCode = "InvalidParameterValue"
)

// referenceFake is an in-memory EC2 API for transit gateway prefix list references. It keeps them in an awsfake store
// under the type, in the type's property format, with the state under "State" and the reads that showed it under
// "reads". It follows the rules in prefixListReferenceAPI, and where AWS's docs are silent it takes the side that is
// harder for the handler: a reference shows each transitional state for referenceStateReads reads, and AWS rejects
// every change while the route table is pending.
type referenceFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var _ PrefixListReferenceAPI = (*referenceFake)(nil)

// addGateways adds the fake's route tables, prefix lists, and attachments to store.
func addGateways(store *awsfake.CloudControl) {
	store.Put(gatewayTableStoreType, referenceTestTable, map[string]any{"TransitGatewayId": referenceTestGateway, "State": "available"})
	store.Put(gatewayTableStoreType, referenceTestOtherTable, map[string]any{"TransitGatewayId": "tgw-0fedcba9876543210", "State": "available"})
	for _, list := range []string{referenceTestList, referenceTestOtherList} {
		store.Put(prefixListStoreType, list, map[string]any{"OwnerId": "123456789012"})
	}
	store.Put(gatewayAttachmentStoreType, referenceTestAttachment, map[string]any{"TransitGatewayId": referenceTestGateway, "ResourceId": "vpc-0123456789abcdef0"})
	store.Put(gatewayAttachmentStoreType, referenceTestOtherAttachment, map[string]any{"TransitGatewayId": referenceTestGateway, "ResourceId": "vpc-0123456789abcdef1"})
	store.Put(gatewayAttachmentStoreType, referenceTestForeignAttachment, map[string]any{"TransitGatewayId": "tgw-0fedcba9876543210", "ResourceId": "vpc-0fedcba9876543210"})
}

func newReferenceFake(store *awsfake.CloudControl) *referenceFake {
	return &referenceFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *referenceFake) begin(method string, opts []func(*awsec2.Options)) error {
	f.calls[method]++
	if regionOf(opts) == "" {
		return fmt.Errorf("the call %s has no region", method)
	}
	return f.errs[method]
}

// holdTable makes the route table pending until the returned function frees it.
func (f *referenceFake) holdTable(table string) func() {
	set := func(state string) {
		t := f.store.Resource(gatewayTableStoreType, table)
		t["State"] = state
		f.store.Put(gatewayTableStoreType, table, t)
	}
	set("pending")
	return func() { set("available") }
}

// target checks the route table, prefix list, and target of a create or modify, and returns the route table.
func (f *referenceFake) target(table *string, list *string, attachment *string, blackhole *bool) error {
	if table == nil || list == nil {
		return fault("MissingParameter")
	}
	switch {
	case attachment != nil && aws.ToBool(blackhole):
		return fault("InvalidParameterCombination")
	case attachment == nil && !aws.ToBool(blackhole):
		return fault("MissingParameter")
	}
	t := f.store.Resource(gatewayTableStoreType, *table)
	if t == nil {
		return fault(referenceRouteTableNotFound)
	}
	if t["State"] != "available" {
		return fault(referenceBusy)
	}
	if f.store.Resource(prefixListStoreType, *list) == nil {
		return fault(referencePrefixListNotFound)
	}
	if attachment != nil {
		a := f.store.Resource(gatewayAttachmentStoreType, *attachment)
		if a == nil {
			return fault("InvalidTransitGatewayAttachmentID.NotFound")
		}
		if a["TransitGatewayId"] != t["TransitGatewayId"] {
			return fault(referenceOtherGatewayCode)
		}
	}
	return nil
}

// put saves the reference with its target and state.
func (f *referenceFake) put(table string, list string, attachment *string, state types.TransitGatewayPrefixListReferenceState) {
	r := map[string]any{
		"TransitGatewayRouteTableId": table,
		"PrefixListId":               list,
		"PrefixListOwnerId":          "123456789012",
		"Blackhole":                  attachment == nil,
		"State":                      string(state),
		"reads":                      0,
	}
	if attachment != nil {
		r["TransitGatewayAttachmentId"] = *attachment
	}
	f.store.Put(prefixListReferenceType, table+"|"+list, r)
}

// referenceOf returns the reference as AWS shows it.
func (f *referenceFake) referenceOf(r map[string]any) types.TransitGatewayPrefixListReference {
	out := types.TransitGatewayPrefixListReference{
		TransitGatewayRouteTableId: aws.String(awsapi.String(r, "TransitGatewayRouteTableId")),
		PrefixListId:               aws.String(awsapi.String(r, "PrefixListId")),
		PrefixListOwnerId:          aws.String("123456789012"),
		Blackhole:                  aws.Bool(r["Blackhole"] == true),
		State:                      types.TransitGatewayPrefixListReferenceState(awsapi.String(r, "State")),
	}
	if out.State == "" {
		// A reference the suite put in the store has no state of the fake's.
		out.State = types.TransitGatewayPrefixListReferenceStateAvailable
	}
	if attachment := awsapi.String(r, "TransitGatewayAttachmentId"); attachment != "" {
		a := f.store.Resource(gatewayAttachmentStoreType, attachment)
		out.TransitGatewayAttachment = &types.TransitGatewayPrefixListAttachment{
			TransitGatewayAttachmentId: aws.String(attachment),
			ResourceId:                 aws.String(awsapi.String(a, "ResourceId")),
			ResourceType:               types.TransitGatewayAttachmentResourceTypeVpc,
		}
	}
	return out
}

func (f *referenceFake) CreateTransitGatewayPrefixListReference(ctx context.Context, in *awsec2.CreateTransitGatewayPrefixListReferenceInput, opts ...func(*awsec2.Options)) (*awsec2.CreateTransitGatewayPrefixListReferenceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateTransitGatewayPrefixListReference", opts); err != nil {
		return nil, err
	}
	if err := f.target(in.TransitGatewayRouteTableId, in.PrefixListId, in.TransitGatewayAttachmentId, in.Blackhole); err != nil {
		return nil, err
	}
	if f.store.Resource(prefixListReferenceType, *in.TransitGatewayRouteTableId+"|"+*in.PrefixListId) != nil {
		return nil, fault(referenceExists)
	}
	f.put(*in.TransitGatewayRouteTableId, *in.PrefixListId, in.TransitGatewayAttachmentId, types.TransitGatewayPrefixListReferenceStatePending)
	r := f.referenceOf(f.store.Resource(prefixListReferenceType, *in.TransitGatewayRouteTableId+"|"+*in.PrefixListId))
	return &awsec2.CreateTransitGatewayPrefixListReferenceOutput{TransitGatewayPrefixListReference: &r}, nil
}

func (f *referenceFake) ModifyTransitGatewayPrefixListReference(ctx context.Context, in *awsec2.ModifyTransitGatewayPrefixListReferenceInput, opts ...func(*awsec2.Options)) (*awsec2.ModifyTransitGatewayPrefixListReferenceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ModifyTransitGatewayPrefixListReference", opts); err != nil {
		return nil, err
	}
	if err := f.target(in.TransitGatewayRouteTableId, in.PrefixListId, in.TransitGatewayAttachmentId, in.Blackhole); err != nil {
		return nil, err
	}
	id := *in.TransitGatewayRouteTableId + "|" + *in.PrefixListId
	if r := f.store.Resource(prefixListReferenceType, id); r == nil || r["State"] == string(types.TransitGatewayPrefixListReferenceStateDeleting) {
		return nil, fault(referencePrefixListNotFound)
	}
	f.put(*in.TransitGatewayRouteTableId, *in.PrefixListId, in.TransitGatewayAttachmentId, types.TransitGatewayPrefixListReferenceStateModifying)
	r := f.referenceOf(f.store.Resource(prefixListReferenceType, id))
	return &awsec2.ModifyTransitGatewayPrefixListReferenceOutput{TransitGatewayPrefixListReference: &r}, nil
}

func (f *referenceFake) DeleteTransitGatewayPrefixListReference(ctx context.Context, in *awsec2.DeleteTransitGatewayPrefixListReferenceInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayPrefixListReferenceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTransitGatewayPrefixListReference", opts); err != nil {
		return nil, err
	}
	if in.TransitGatewayRouteTableId == nil || in.PrefixListId == nil {
		return nil, fault("MissingParameter")
	}
	t := f.store.Resource(gatewayTableStoreType, *in.TransitGatewayRouteTableId)
	if t == nil {
		return nil, fault(referenceRouteTableNotFound)
	}
	if t["State"] != "available" {
		return nil, fault(referenceBusy)
	}
	id := *in.TransitGatewayRouteTableId + "|" + *in.PrefixListId
	r := f.store.Resource(prefixListReferenceType, id)
	// AWS answered a delete of a reference it was deleting as one it doesn't have.
	if r == nil || r["State"] == string(types.TransitGatewayPrefixListReferenceStateDeleting) {
		return nil, fault(referencePrefixListNotFound)
	}
	r["State"], r["reads"] = string(types.TransitGatewayPrefixListReferenceStateDeleting), 0
	f.store.Put(prefixListReferenceType, id, r)
	out := f.referenceOf(r)
	return &awsec2.DeleteTransitGatewayPrefixListReferenceOutput{TransitGatewayPrefixListReference: &out}, nil
}

// read counts a read of the reference, and moves it to its next state once it has shown a transitional one for
// referenceStateReads reads. The read that moves it on shows its next state.
func (f *referenceFake) read(id string) {
	r := f.store.Resource(prefixListReferenceType, id)
	state := types.TransitGatewayPrefixListReferenceState(awsapi.String(r, "State"))
	if state == "" || state == types.TransitGatewayPrefixListReferenceStateAvailable {
		return
	}
	reads := 0
	switch n := r["reads"].(type) {
	case int:
		reads = n
	case float64:
		reads = int(n)
	}
	if reads < referenceStateReads {
		r["reads"] = reads + 1
		f.store.Put(prefixListReferenceType, id, r)
		return
	}
	if state == types.TransitGatewayPrefixListReferenceStateDeleting {
		f.store.Remove(prefixListReferenceType, id)
		return
	}
	r["State"] = string(types.TransitGatewayPrefixListReferenceStateAvailable)
	f.store.Put(prefixListReferenceType, id, r)
}

// referenceFilters are the filters of GetTransitGatewayPrefixListReferences the fake supports.
var referenceFilters = map[string]func(r types.TransitGatewayPrefixListReference, values []string) bool{
	"prefix-list-id": func(r types.TransitGatewayPrefixListReference, values []string) bool {
		return slices.Contains(values, aws.ToString(r.PrefixListId))
	},
	"state": func(r types.TransitGatewayPrefixListReference, values []string) bool {
		return slices.Contains(values, string(r.State))
	},
	"is-blackhole": func(r types.TransitGatewayPrefixListReference, values []string) bool {
		return slices.Contains(values, strconv.FormatBool(aws.ToBool(r.Blackhole)))
	},
}

func (f *referenceFake) GetTransitGatewayPrefixListReferences(ctx context.Context, in *awsec2.GetTransitGatewayPrefixListReferencesInput, opts ...func(*awsec2.Options)) (*awsec2.GetTransitGatewayPrefixListReferencesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetTransitGatewayPrefixListReferences", opts); err != nil {
		return nil, err
	}
	if in.TransitGatewayRouteTableId == nil {
		return nil, fault("MissingParameter")
	}
	if in.MaxResults != nil && (*in.MaxResults < 5 || *in.MaxResults > 1000) {
		return nil, fault("InvalidParameterValue")
	}
	for _, filter := range in.Filters {
		if referenceFilters[aws.ToString(filter.Name)] == nil {
			return nil, fault("InvalidParameterValue")
		}
	}
	if f.store.Resource(gatewayTableStoreType, *in.TransitGatewayRouteTableId) == nil {
		return nil, fault(referenceRouteTableNotFound)
	}
	ids := slices.DeleteFunc(f.store.List(prefixListReferenceType), func(id string) bool {
		return !strings.HasPrefix(id, *in.TransitGatewayRouteTableId+"|")
	})
	matched := []types.TransitGatewayPrefixListReference{}
	for _, id := range ids {
		f.read(id)
		r := f.store.Resource(prefixListReferenceType, id)
		if r == nil {
			continue
		}
		ref := f.referenceOf(r)
		if !slices.ContainsFunc(in.Filters, func(filter types.Filter) bool {
			return !referenceFilters[aws.ToString(filter.Name)](ref, filter.Values)
		}) {
			matched = append(matched, ref)
		}
	}
	limit := len(matched)
	if in.MaxResults != nil {
		limit = int(*in.MaxResults)
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil || start > len(matched) {
			return nil, fault("InvalidNextToken")
		}
	}
	end := min(start+limit, len(matched))
	out := &awsec2.GetTransitGatewayPrefixListReferencesOutput{TransitGatewayPrefixListReferences: matched[start:end]}
	if end < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}
