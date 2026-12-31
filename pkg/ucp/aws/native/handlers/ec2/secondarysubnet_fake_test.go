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
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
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
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// subnetTestNetwork is the fake's secondary network, with the CIDR block subnetTestNetworkCidr, and
	// subnetTestOtherNetwork another one.
	subnetTestNetwork      = "sn-0123456789abcdef0"
	subnetTestNetworkCidr  = "172.31.0.0/16"
	subnetTestOtherNetwork = "sn-0fedcba9876543210"

	// networkStoreType keeps the fake's secondary networks, and deletedSubnetStoreType the subnets AWS still lists as
	// delete-complete, apart from the subnets the handler serves.
	networkStoreType       = "fake::AWS::EC2::SecondaryNetwork"
	deletedSubnetStoreType = "fake::deleted::" + secondarySubnetType

	// subnetStateReads is how many reads show a subnet in a state before it moves on: create-in-progress before
	// create-complete, delete-in-progress before delete-complete, and delete-complete before AWS no longer lists it.
	// A subnet AWS no longer lists is still one AWS had, so a read that names it before then finds it.
	subnetStateReads = 1

	// subnetQuota is how many subnets AWS allows in a secondary network.
	subnetQuota = 200
)

// subnetZones are the Availability Zones, by name and ID, where the fake creates secondary subnets, as AWS listed in
// us-west-2.
var subnetZones = map[string]string{"us-west-2a": "usw2-az2", "us-west-2b": "usw2-az1", "us-west-2c": "usw2-az3", "us-west-2d": "usw2-az4"}

// subnetIDForm is the form of a secondary subnet ID.
var subnetIDForm = regexp.MustCompile(`^ss-[0-9a-f]+$`)

// subnetFake is an in-memory EC2 API for secondary subnets. It keeps them in an awsfake store under the type, in the
// type's property format, with the state under "State" and the number of reads it has shown it under "reads". It
// follows the rules in secondarySubnetAPI, and where AWS's docs are silent it takes the side that is harder for the
// handler: a subnet shows each transitional state for subnetStateReads reads, a deleted one is listed as
// delete-complete for a while, and AWS rejects a delete of a subnet in any state but create-complete.
type subnetFake struct {
	store  *awsfake.CloudControl
	failer nativetest.Failer

	mu   sync.Mutex
	next int

	// tokens maps a region and client token to the subnet the create with it made, and the create's values.
	tokens map[string]subnetToken

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

type subnetToken struct {
	id     string
	values string
}

var _ SecondarySubnetAPI = (*subnetFake)(nil)

// addNetworks adds the fake's secondary networks to store.
func addNetworks(store *awsfake.CloudControl) {
	store.Put(networkStoreType, subnetTestNetwork, map[string]any{"Cidr": subnetTestNetworkCidr})
	store.Put(networkStoreType, subnetTestOtherNetwork, map[string]any{"Cidr": "10.0.0.0/12"})
}

func newSubnetFake(store *awsfake.CloudControl) *subnetFake {
	return &subnetFake{store: store, tokens: map[string]subnetToken{}, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *subnetFake) begin(method string, opts []func(*awsec2.Options)) error {
	f.calls[method]++
	if regionOf(opts) == "" {
		return fmt.Errorf("the call %s has no region", method)
	}
	return f.errs[method]
}

// change makes a call that changes AWS, failing it before or after it takes effect as the failer says.
func (f *subnetFake) change(apply func()) error {
	if err := f.failer.Before(); err != nil {
		return err
	}
	apply()
	return f.failer.After()
}

// checkSubnet checks the values of a create against AWS's rules and the network's other subnets.
func (f *subnetFake) checkSubnet(in *awsec2.CreateSecondarySubnetInput) error {
	if in.SecondaryNetworkId == nil || in.Ipv4CidrBlock == nil {
		return fault("MissingParameter")
	}
	switch {
	case in.AvailabilityZone != nil && in.AvailabilityZoneId != nil:
		return fault("InvalidParameterCombination")
	case in.AvailabilityZone == nil && in.AvailabilityZoneId == nil:
		return fault("MissingParameter")
	case in.AvailabilityZone != nil && subnetZones[*in.AvailabilityZone] == "",
		in.AvailabilityZoneId != nil && !slices.Contains(slices.Collect(maps.Values(subnetZones)), *in.AvailabilityZoneId):
		return fault("InvalidAvailabilityZone")
	}
	for _, spec := range in.TagSpecifications {
		if spec.ResourceType != types.ResourceTypeSecondarySubnet || len(spec.Tags) > secondarySubnetTagLimit {
			return fault("InvalidParameter")
		}
	}
	network := f.store.Resource(networkStoreType, *in.SecondaryNetworkId)
	if network == nil {
		return fault("InvalidSecondaryNetworkId.NotFound")
	}
	cidr, err := netip.ParsePrefix(*in.Ipv4CidrBlock)
	switch {
	case err != nil || !cidr.Addr().Is4():
		return fault("InvalidParameterValue")
	case cidr.Masked() != cidr:
		return fault("InvalidCidrBlock.Malformed")
	case cidr.Bits() < 12 || cidr.Bits() > 28:
		return fault("InvalidSecondarySubnet.Range")
	}
	if outer := netip.MustParsePrefix(network["Cidr"].(string)); !outer.Contains(cidr.Addr()) || cidr.Bits() < outer.Bits() {
		return fault("InvalidSecondarySubnet.Range")
	}
	subnets := 0
	for _, id := range f.store.List(secondarySubnetType) {
		s := f.store.Resource(secondarySubnetType, id)
		if s["SecondaryNetworkId"] != *in.SecondaryNetworkId {
			continue
		}
		subnets++
		if netip.MustParsePrefix(s["Ipv4CidrBlock"].(string)).Overlaps(cidr) {
			return fault("InvalidSecondarySubnet.Conflict")
		}
	}
	if subnets >= subnetQuota {
		return fault("SecondarySubnetLimitExceeded")
	}
	return nil
}

func (f *subnetFake) CreateSecondarySubnet(ctx context.Context, in *awsec2.CreateSecondarySubnetInput, opts ...func(*awsec2.Options)) (*awsec2.CreateSecondarySubnetOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateSecondarySubnet", opts); err != nil {
		return nil, err
	}
	token := ""
	values := ""
	if in.ClientToken != nil {
		if len(*in.ClientToken) > 64 {
			return nil, fault("InvalidParameterValue")
		}
		token = regionOf(opts) + "|" + *in.ClientToken
		copied := *in
		copied.ClientToken = nil
		b, _ := json.Marshal(copied)
		values = string(b)
		if used, ok := f.tokens[token]; ok {
			if used.values != values {
				return nil, fault(secondarySubnetMismatch)
			}
			s := f.subnetOf(used.id)
			return &awsec2.CreateSecondarySubnetOutput{SecondarySubnet: &s, ClientToken: in.ClientToken}, nil
		}
	}
	if err := f.checkSubnet(in); err != nil {
		return nil, err
	}
	f.next++
	id := fmt.Sprintf("ss-%017x", f.next)
	zone, zoneID := aws.ToString(in.AvailabilityZone), aws.ToString(in.AvailabilityZoneId)
	for name, zid := range subnetZones {
		if name == zone || zid == zoneID {
			zone, zoneID = name, zid
		}
	}
	props := map[string]any{
		"SecondarySubnetId":    id,
		"SecondarySubnetArn":   "arn:aws:ec2:us-west-2:123456789012:secondary-subnet/" + id,
		"SecondaryNetworkId":   *in.SecondaryNetworkId,
		"SecondaryNetworkType": "rdma",
		"OwnerId":              "123456789012",
		"Ipv4CidrBlock":        *in.Ipv4CidrBlock,
		"AvailabilityZone":     zone,
		"AvailabilityZoneId":   zoneID,
		"State":                string(types.SecondarySubnetStateCreateInProgress),
		"reads":                0,
	}
	tags := []any{}
	for _, spec := range in.TagSpecifications {
		for _, tag := range spec.Tags {
			tags = append(tags, map[string]any{"Key": aws.ToString(tag.Key), "Value": aws.ToString(tag.Value)})
		}
	}
	if len(tags) > 0 {
		props["Tags"] = tags
	}
	err := f.change(func() {
		f.store.Put(secondarySubnetType, id, props)
		if token != "" {
			f.tokens[token] = subnetToken{id: id, values: values}
		}
	})
	if err != nil {
		return nil, err
	}
	s := f.subnetOf(id)
	return &awsec2.CreateSecondarySubnetOutput{SecondarySubnet: &s, ClientToken: in.ClientToken}, nil
}

// stored returns the subnet as the store has it, listed or deleted, and the store type that has it.
func (f *subnetFake) stored(id string) (map[string]any, string) {
	for _, typeName := range []string{secondarySubnetType, deletedSubnetStoreType} {
		if s := f.store.Resource(typeName, id); s != nil {
			return s, typeName
		}
	}
	return nil, ""
}

// subnetOf returns the subnet with the ID as AWS shows it, without counting a read.
func (f *subnetFake) subnetOf(id string) types.SecondarySubnet {
	s, _ := f.stored(id)
	out := types.SecondarySubnet{
		SecondarySubnetId:    aws.String(id),
		SecondarySubnetArn:   aws.String(awsapi.String(s, "SecondarySubnetArn")),
		SecondaryNetworkId:   aws.String(awsapi.String(s, "SecondaryNetworkId")),
		SecondaryNetworkType: types.SecondaryNetworkType(awsapi.String(s, "SecondaryNetworkType")),
		OwnerId:              aws.String(awsapi.String(s, "OwnerId")),
		AvailabilityZone:     aws.String(awsapi.String(s, "AvailabilityZone")),
		AvailabilityZoneId:   aws.String(awsapi.String(s, "AvailabilityZoneId")),
		State:                types.SecondarySubnetState(awsapi.String(s, "State")),
		Ipv4CidrBlockAssociations: []types.SecondarySubnetIpv4CidrBlockAssociation{{
			AssociationId: aws.String("ss-cidr-assoc-" + strings.TrimPrefix(id, "ss-")),
			CidrBlock:     aws.String(awsapi.String(s, "Ipv4CidrBlock")),
			State:         types.SecondarySubnetCidrBlockAssociationStateAssociated,
		}},
	}
	if out.State == "" {
		// A subnet the suite put in the store has no state of the fake's.
		out.State = types.SecondarySubnetStateCreateComplete
	}
	for _, tag := range awsapi.Tags(s) {
		out.Tags = append(out.Tags, types.Tag{Key: aws.String(tag.Key), Value: aws.String(tag.Value)})
	}
	return out
}

// read counts a read of the subnet, and moves it to its next state once it has shown a transitional one for
// subnetStateReads reads.
func (f *subnetFake) read(id string) {
	s, typeName := f.stored(id)
	state := types.SecondarySubnetState(awsapi.String(s, "State"))
	if !slices.Contains([]types.SecondarySubnetState{types.SecondarySubnetStateCreateInProgress, types.SecondarySubnetStateDeleteInProgress, types.SecondarySubnetStateDeleteComplete}, state) {
		return
	}
	reads := 0
	switch n := s["reads"].(type) {
	case int:
		reads = n
	case float64:
		reads = int(n)
	}
	if reads < subnetStateReads {
		s["reads"] = reads + 1
		f.store.Put(typeName, id, s)
		return
	}
	// The read that moves the subnet on shows its next state, and counts as a read of it.
	s["reads"] = 1
	switch state {
	case types.SecondarySubnetStateCreateInProgress:
		s["State"] = string(types.SecondarySubnetStateCreateComplete)
		f.store.Put(typeName, id, s)
	case types.SecondarySubnetStateDeleteInProgress:
		s["State"] = string(types.SecondarySubnetStateDeleteComplete)
		f.store.Remove(secondarySubnetType, id)
		f.store.Put(deletedSubnetStoreType, id, s)
	default:
		f.store.Remove(deletedSubnetStoreType, id)
	}
}

func (f *subnetFake) DescribeSecondarySubnets(ctx context.Context, in *awsec2.DescribeSecondarySubnetsInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeSecondarySubnetsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeSecondarySubnets", opts); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 5 || *in.MaxResults > 1000) {
		return nil, fault("InvalidParameterValue")
	}
	for _, id := range in.SecondarySubnetIds {
		if !subnetIDForm.MatchString(id) {
			return nil, fault("InvalidSecondarySubnetId.Malformed")
		}
		if s, _ := f.stored(id); s == nil {
			return nil, fault(secondarySubnetNotFound)
		}
	}
	ids := slices.Concat(f.store.List(secondarySubnetType), f.store.List(deletedSubnetStoreType))
	slices.Sort(ids)
	ids = slices.DeleteFunc(ids, func(id string) bool {
		return len(in.SecondarySubnetIds) > 0 && !slices.Contains(in.SecondarySubnetIds, id)
	})
	for _, id := range ids {
		f.read(id)
	}
	matched := []types.SecondarySubnet{}
	for _, id := range ids {
		if s, _ := f.stored(id); s == nil {
			continue
		}
		s := f.subnetOf(id)
		for _, filter := range in.Filters {
			switch aws.ToString(filter.Name) {
			case "secondary-network-id":
				if !slices.Contains(filter.Values, aws.ToString(s.SecondaryNetworkId)) {
					s.SecondarySubnetId = nil
				}
			case "state":
				if !slices.Contains(filter.Values, string(s.State)) {
					s.SecondarySubnetId = nil
				}
			default:
				return nil, fault("InvalidParameterValue")
			}
		}
		if s.SecondarySubnetId != nil {
			matched = append(matched, s)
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
	out := &awsec2.DescribeSecondarySubnetsOutput{SecondarySubnets: matched[start:end]}
	if end < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

func (f *subnetFake) DeleteSecondarySubnet(ctx context.Context, in *awsec2.DeleteSecondarySubnetInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteSecondarySubnetOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteSecondarySubnet", opts); err != nil {
		return nil, err
	}
	id := aws.ToString(in.SecondarySubnetId)
	s, _ := f.stored(id)
	if s == nil {
		return nil, fault(secondarySubnetNotFound)
	}
	if f.subnetOf(id).State != types.SecondarySubnetStateCreateComplete {
		return nil, fault(secondarySubnetBusy)
	}
	err := f.change(func() {
		s["State"], s["reads"] = string(types.SecondarySubnetStateDeleteInProgress), 0
		f.store.Put(secondarySubnetType, id, s)
	})
	if err != nil {
		return nil, err
	}
	out := f.subnetOf(id)
	return &awsec2.DeleteSecondarySubnetOutput{SecondarySubnet: &out}, nil
}

// tagged returns the subnets a CreateTags or DeleteTags call names, and checks its tags.
func (f *subnetFake) tagged(resources []string, tags []types.Tag, create bool) ([]string, error) {
	if len(resources) == 0 || create && len(tags) == 0 {
		return nil, fault("MissingParameter")
	}
	out := []string{}
	for _, id := range resources {
		s, _ := f.stored(id)
		switch {
		case s != nil:
			out = append(out, id)
		case create:
			return nil, fault(secondarySubnetNotFound)
		}
		// AWS deletes the tags of a resource it doesn't have without an error.
	}
	for _, tag := range tags {
		key := aws.ToString(tag.Key)
		if key == "" || len(key) > 128 || len(aws.ToString(tag.Value)) > 256 || strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, fault("InvalidParameterValue")
		}
	}
	return out, nil
}

// setTags saves the subnet's tags.
func (f *subnetFake) setTags(id string, tags map[string]string) {
	s, typeName := f.stored(id)
	delete(s, "Tags")
	if list := awsapi.TagList(tags); list != nil {
		s["Tags"] = list
	}
	f.store.Put(typeName, id, s)
}

// tagsOfSubnet returns the subnet's tags by key.
func (f *subnetFake) tagsOfSubnet(id string) map[string]string {
	s, _ := f.stored(id)
	out := map[string]string{}
	for _, tag := range awsapi.Tags(s) {
		out[tag.Key] = tag.Value
	}
	return out
}

func (f *subnetFake) CreateTags(ctx context.Context, in *awsec2.CreateTagsInput, opts ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateTags", opts); err != nil {
		return nil, err
	}
	ids, err := f.tagged(in.Resources, in.Tags, true)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		tags := f.tagsOfSubnet(id)
		for _, tag := range in.Tags {
			tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
		if len(tags) > secondarySubnetTagLimit {
			return nil, fault("TagLimitExceeded")
		}
	}
	err = f.change(func() {
		for _, id := range ids {
			tags := f.tagsOfSubnet(id)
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

func (f *subnetFake) DeleteTags(ctx context.Context, in *awsec2.DeleteTagsInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTags", opts); err != nil {
		return nil, err
	}
	ids, err := f.tagged(in.Resources, in.Tags, false)
	if err != nil {
		return nil, err
	}
	err = f.change(func() {
		for _, id := range ids {
			tags := f.tagsOfSubnet(id)
			for key, value := range tags {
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
