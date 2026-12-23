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
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// mainTestVpc and mainTestOtherVpc are the fake's VPCs. mainTestOriginal is mainTestVpc's main route table before
	// any deploy, and mainTestTable and mainTestChanged are other route tables of it. mainTestForeign is the main route
	// table of mainTestOtherVpc.
	mainTestVpc      = "vpc-0a1b2c3d4e5f60718"
	mainTestOtherVpc = "vpc-0f1e2d3c4b5a69788"
	mainTestOriginal = "rtb-0000000000000000a"
	mainTestTable    = "rtb-0000000000000000b"
	mainTestChanged  = "rtb-0000000000000000c"
	mainTestForeign  = "rtb-0000000000000000d"

	// routeTableStoreType keeps the fake's route tables with their tags, and vpcMainStoreType the main association of
	// each VPC, apart from the resources the handler serves.
	routeTableStoreType = "fake::AWS::EC2::RouteTable"
	vpcMainStoreType    = "fake::AWS::EC2::VPCMainAssociation"

	// tagLagReads is how many reads of a route table still show the tags it had before a change, and mainLagReads how
	// many reads of a VPC still show the main association it had before a change. They differ, so a read can show a
	// new main route table with the tags from before.
	tagLagReads  = 2
	mainLagReads = 1
)

// mainFake is an in-memory EC2 API for the main route table of a VPC. It keeps route tables with their tags and the
// main association of each VPC in an awsfake store. It also keeps, under the type, a resource for each marker's key on
// a route table, in the type's property format, so the suite sees the resources the handler
// serves. Before each call, it takes a change the suite made to those resources as a change outside Radius: a
// resource removed removes its tag, a resource added adds it, and another RouteTableId changes the VPC's main route
// table. It follows the rules in mainRouteTableAPI, and where AWS's docs are silent it takes the side that is harder
// for the handler: a read shows a route table's tags as they were before a change for tagLagReads more reads, and a
// VPC's main association for mainLagReads more reads.
type mainFake struct {
	store  *awsfake.CloudControl
	failer nativetest.Failer

	mu   sync.Mutex
	next int

	// tagLag maps a route table to the tags reads show until the count runs out, and mainLag a VPC to its main
	// association.
	tagLag  map[string]*mainLag
	mainLag map[string]*mainLag

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

type mainLag struct {
	reads int
	value map[string]any
}

var _ MainRouteTableAPI = (*mainFake)(nil)

// addVpcs adds the fake's VPCs and route tables to store.
func addVpcs(store *awsfake.CloudControl) {
	for _, t := range []struct{ id, vpc string }{
		{mainTestOriginal, mainTestVpc}, {mainTestTable, mainTestVpc}, {mainTestChanged, mainTestVpc}, {mainTestForeign, mainTestOtherVpc},
	} {
		store.Put(routeTableStoreType, t.id, map[string]any{"RouteTableId": t.id, "VpcId": t.vpc, "Tags": map[string]any{}})
	}
	store.Put(vpcMainStoreType, mainTestVpc, map[string]any{"RouteTableId": mainTestOriginal, "AssociationId": "rtbassoc-00000000000000001"})
	store.Put(vpcMainStoreType, mainTestOtherVpc, map[string]any{"RouteTableId": mainTestForeign, "AssociationId": "rtbassoc-00000000000000002"})
}

func newMainFake(store *awsfake.CloudControl) *mainFake {
	return &mainFake{store: store, tagLag: map[string]*mainLag{}, mainLag: map[string]*mainLag{}, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *mainFake) begin(method string, opts []func(*awsec2.Options)) error {
	f.calls[method]++
	if regionOf(opts) == "" {
		return fmt.Errorf("the call %s has no region", method)
	}
	f.pull()
	return f.errs[method]
}

// change makes a call that changes AWS, failing it before or after it takes effect as the failer says. The resources
// of the type follow what the call changed.
func (f *mainFake) change(apply func()) error {
	if err := f.failer.Before(); err != nil {
		return err
	}
	apply()
	f.push()
	return f.failer.After()
}

// tagsOf returns a route table's tags.
func tagsOf(t map[string]any) map[string]any {
	tags, _ := t["Tags"].(map[string]any)
	if tags == nil {
		return map[string]any{}
	}
	return tags
}

// setTags saves a route table's tags, and makes reads show the tags it had before for tagLagReads reads.
func (f *mainFake) setTags(id string, tags map[string]any) {
	t := f.store.Resource(routeTableStoreType, id)
	if _, ok := f.tagLag[id]; !ok {
		f.tagLag[id] = &mainLag{reads: tagLagReads, value: map[string]any{"Tags": maps.Clone(tagsOf(t))}}
	}
	t["Tags"] = tags
	f.store.Put(routeTableStoreType, id, t)
}

// setMain makes the route table the VPC's main route table with a new association, and returns its ID. lag makes reads
// show the association it had before for mainLagReads reads.
func (f *mainFake) setMain(vpc string, table string, lag bool) string {
	f.next++
	association := fmt.Sprintf("rtbassoc-%017x", 0x100+f.next)
	if _, ok := f.mainLag[vpc]; !ok && lag {
		f.mainLag[vpc] = &mainLag{reads: mainLagReads, value: f.store.Resource(vpcMainStoreType, vpc)}
	}
	f.store.Put(vpcMainStoreType, vpc, map[string]any{"RouteTableId": table, "AssociationId": association})
	return association
}

// markers returns the identifiers of the resources whose keys route tables have, each with the route table.
func (f *mainFake) markers() map[string]string {
	out := map[string]string{}
	for _, id := range f.store.List(routeTableStoreType) {
		t := f.store.Resource(routeTableStoreType, id)
		for key := range tagsOf(t) {
			if marker := markerOfKey(key); marker != "" {
				out[awsapi.String(t, "VpcId")+"|"+marker] = id
			}
		}
	}
	return out
}

// pull takes the changes the suite made to the resources of the type since the last call as changes outside Radius.
func (f *mainFake) pull() {
	for identifier, table := range f.markers() {
		if f.store.Resource(mainRouteTableAssociationType, identifier) == nil {
			_, marker, _ := strings.Cut(identifier, "|")
			tags := tagsOf(f.store.Resource(routeTableStoreType, table))
			delete(tags, markerKey(marker))
			f.setTags(table, tags)
			delete(f.tagLag, table)
		}
	}
	held := f.markers()
	for _, identifier := range f.store.List(mainRouteTableAssociationType) {
		r := f.store.Resource(mainRouteTableAssociationType, identifier)
		vpc, marker, _ := strings.Cut(identifier, "|")
		main := f.store.Resource(vpcMainStoreType, vpc)
		if main == nil {
			continue
		}
		if _, ok := held[identifier]; !ok {
			table := awsapi.String(r, "OriginalRouteTableId")
			if f.store.Resource(routeTableStoreType, table) == nil {
				table = awsapi.String(main, "RouteTableId")
			}
			tags := tagsOf(f.store.Resource(routeTableStoreType, table))
			tags[markerKey(marker)] = vpc
			f.setTags(table, tags)
			delete(f.tagLag, table)
		}
		if table := awsapi.String(r, "RouteTableId"); table != "" && table != main["RouteTableId"] && f.store.Resource(routeTableStoreType, table) != nil {
			f.setMain(vpc, table, false)
		}
	}
	f.push()
}

// push saves a resource of the type for each route table with a marker, with its VPC's main route table.
func (f *mainFake) push() {
	for _, identifier := range f.store.List(mainRouteTableAssociationType) {
		f.store.Remove(mainRouteTableAssociationType, identifier)
	}
	for identifier, table := range f.markers() {
		vpc, marker, _ := strings.Cut(identifier, "|")
		main := f.store.Resource(vpcMainStoreType, vpc)
		f.store.Put(mainRouteTableAssociationType, identifier, map[string]any{
			"VpcId": vpc, "Marker": marker, "RouteTableId": main["RouteTableId"], "AssociationId": main["AssociationId"], "OriginalRouteTableId": table,
		})
	}
}

func (f *mainFake) ReplaceRouteTableAssociation(ctx context.Context, in *awsec2.ReplaceRouteTableAssociationInput, opts ...func(*awsec2.Options)) (*awsec2.ReplaceRouteTableAssociationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ReplaceRouteTableAssociation", opts); err != nil {
		return nil, err
	}
	if in.AssociationId == nil || in.RouteTableId == nil {
		return nil, fault("MissingParameter")
	}
	vpc := ""
	for _, id := range f.store.List(vpcMainStoreType) {
		if f.store.Resource(vpcMainStoreType, id)["AssociationId"] == *in.AssociationId {
			vpc = id
		}
	}
	if vpc == "" {
		return nil, fault(mainAssociationNotFound)
	}
	table := f.store.Resource(routeTableStoreType, *in.RouteTableId)
	if table == nil {
		return nil, fault("InvalidRouteTableID.NotFound")
	}
	if table["VpcId"] != vpc {
		return nil, fault(mainOtherVpcCode)
	}
	association := *in.AssociationId
	err := f.change(func() {
		// AWS keeps the association of a route table that is already main.
		if f.store.Resource(vpcMainStoreType, vpc)["RouteTableId"] != *in.RouteTableId {
			association = f.setMain(vpc, *in.RouteTableId, true)
		}
	})
	if err != nil {
		return nil, err
	}
	return &awsec2.ReplaceRouteTableAssociationOutput{
		NewAssociationId: aws.String(association),
		AssociationState: &types.RouteTableAssociationState{State: types.RouteTableAssociationStateCodeAssociated},
	}, nil
}

// tagged checks the route tables and tags of a CreateTags or DeleteTags call, and returns the route tables AWS has.
// AWS deletes the tags of a resource it doesn't have without an error.
func (f *mainFake) tagged(resources []string, tags []types.Tag, create bool) ([]string, error) {
	if len(resources) == 0 || create && len(tags) == 0 {
		return nil, fault("MissingParameter")
	}
	out := []string{}
	for _, id := range resources {
		switch {
		case f.store.Resource(routeTableStoreType, id) != nil:
			out = append(out, id)
		case create:
			return nil, fault("InvalidRouteTableID.NotFound")
		}
	}
	for _, tag := range tags {
		key := aws.ToString(tag.Key)
		if key == "" || len(key) > 128 || len(aws.ToString(tag.Value)) > 256 || strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, fault("InvalidParameterValue")
		}
	}
	return out, nil
}

func (f *mainFake) CreateTags(ctx context.Context, in *awsec2.CreateTagsInput, opts ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateTags", opts); err != nil {
		return nil, err
	}
	tables, err := f.tagged(in.Resources, in.Tags, true)
	if err != nil {
		return nil, err
	}
	for _, id := range tables {
		tags := tagsOf(f.store.Resource(routeTableStoreType, id))
		for _, tag := range in.Tags {
			tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
		if len(tags) > 50 {
			return nil, fault("TagLimitExceeded")
		}
	}
	err = f.change(func() {
		for _, id := range tables {
			tags := tagsOf(f.store.Resource(routeTableStoreType, id))
			for _, tag := range in.Tags {
				tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
			}
			f.setTags(id, tags)
		}
	})
	if err != nil {
		return nil, err
	}
	return &awsec2.CreateTagsOutput{}, nil
}

func (f *mainFake) DeleteTags(ctx context.Context, in *awsec2.DeleteTagsInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTags", opts); err != nil {
		return nil, err
	}
	tables, err := f.tagged(in.Resources, in.Tags, false)
	if err != nil {
		return nil, err
	}
	err = f.change(func() {
		for _, id := range tables {
			tags := tagsOf(f.store.Resource(routeTableStoreType, id))
			for key, value := range maps.Clone(tags) {
				// A tag with a value is deleted only when its value matches, and no tags delete every tag the user set.
				if len(in.Tags) == 0 || slices.ContainsFunc(in.Tags, func(tag types.Tag) bool {
					return aws.ToString(tag.Key) == key && (tag.Value == nil || *tag.Value == value)
				}) {
					delete(tags, key)
				}
			}
			f.setTags(id, tags)
		}
	})
	if err != nil {
		return nil, err
	}
	return &awsec2.DeleteTagsOutput{}, nil
}

// shown returns the route tables, with the tags and main associations reads show now, and counts the read.
func (f *mainFake) shown() []types.RouteTable {
	mains := map[string]map[string]any{}
	for _, vpc := range f.store.List(vpcMainStoreType) {
		mains[vpc] = f.store.Resource(vpcMainStoreType, vpc)
		if lag := f.mainLag[vpc]; lag != nil {
			mains[vpc] = lag.value
		}
	}
	out := []types.RouteTable{}
	for _, id := range f.store.List(routeTableStoreType) {
		t := f.store.Resource(routeTableStoreType, id)
		tags := tagsOf(t)
		if lag := f.tagLag[id]; lag != nil {
			tags = lag.value["Tags"].(map[string]any)
		}
		vpc := awsapi.String(t, "VpcId")
		table := types.RouteTable{RouteTableId: aws.String(id), VpcId: aws.String(vpc), OwnerId: aws.String("123456789012")}
		if main := mains[vpc]; main != nil && main["RouteTableId"] == id {
			table.Associations = []types.RouteTableAssociation{{
				Main:                    aws.Bool(true),
				RouteTableId:            aws.String(id),
				RouteTableAssociationId: aws.String(awsapi.String(main, "AssociationId")),
				AssociationState:        &types.RouteTableAssociationState{State: types.RouteTableAssociationStateCodeAssociated},
			}}
		}
		for _, key := range slices.Sorted(maps.Keys(tags)) {
			table.Tags = append(table.Tags, types.Tag{Key: aws.String(key), Value: aws.String(fmt.Sprint(tags[key]))})
		}
		out = append(out, table)
	}
	for _, lags := range []map[string]*mainLag{f.tagLag, f.mainLag} {
		for key, lag := range lags {
			if lag.reads--; lag.reads <= 0 {
				delete(lags, key)
			}
		}
	}
	return out
}

// mainFilters are the filters of DescribeRouteTables the fake supports, each reporting whether a route table matches
// one of the values.
var mainFilters = map[string]func(t types.RouteTable, values []string) bool{
	"vpc-id": func(t types.RouteTable, values []string) bool { return slices.Contains(values, aws.ToString(t.VpcId)) },
	"route-table-id": func(t types.RouteTable, values []string) bool {
		return slices.Contains(values, aws.ToString(t.RouteTableId))
	},
	"association.main": func(t types.RouteTable, values []string) bool {
		// AWS returns only route tables that have an association for association.main.
		return len(t.Associations) > 0 && slices.Contains(values, strconv.FormatBool(aws.ToBool(t.Associations[0].Main)))
	},
	"tag-key": func(t types.RouteTable, values []string) bool {
		return slices.ContainsFunc(t.Tags, func(tag types.Tag) bool { return slices.Contains(values, aws.ToString(tag.Key)) })
	},
}

func (f *mainFake) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeRouteTables", opts); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 5 || *in.MaxResults > 100) {
		return nil, fault("InvalidParameterValue")
	}
	if in.MaxResults != nil && len(in.RouteTableIds) > 0 {
		return nil, fault("InvalidParameterCombination")
	}
	for _, filter := range in.Filters {
		if mainFilters[aws.ToString(filter.Name)] == nil {
			return nil, fault("InvalidParameterValue")
		}
	}
	for _, id := range in.RouteTableIds {
		if f.store.Resource(routeTableStoreType, id) == nil {
			return nil, fault("InvalidRouteTableID.NotFound")
		}
	}
	matched := []types.RouteTable{}
	for _, t := range f.shown() {
		if len(in.RouteTableIds) > 0 && !slices.Contains(in.RouteTableIds, aws.ToString(t.RouteTableId)) {
			continue
		}
		if !slices.ContainsFunc(in.Filters, func(filter types.Filter) bool { return !mainFilters[aws.ToString(filter.Name)](t, filter.Values) }) {
			matched = append(matched, t)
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
	out := &awsec2.DescribeRouteTablesOutput{RouteTables: matched[start:end]}
	if end < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}
