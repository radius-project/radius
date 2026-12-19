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
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	secondarySubnetType = "AWS::EC2::SecondarySubnet"

	// secondarySubnetNotFound is the code of a secondary subnet EC2 doesn't have, secondarySubnetBusy of a change
	// to one in a state that can't take it, and secondarySubnetMismatch of a create sent again with its client token
	// and other values.
	secondarySubnetNotFound = "InvalidSecondarySubnetId.NotFound"
	secondarySubnetBusy     = "InvalidState"
	secondarySubnetMismatch = "IdempotentParameterMismatch"

	// secondarySubnetVisibility is how long after a create DescribeSecondarySubnets may not show it
	// (native.Options.CreateVisibility). EC2's API is eventually consistent, and AWS doesn't say how long a new
	// resource takes to show, so this is a margin, not a measurement.
	secondarySubnetVisibility = 30 * time.Second

	// secondarySubnetTagLimit is how many tags EC2 allows on a secondary subnet.
	secondarySubnetTagLimit = 50
)

var (
	_ native.Handler   = (*SecondarySubnet)(nil)
	_ native.Validator = (*SecondarySubnet)(nil)

	secondaryNetworkID = idProperty("SecondaryNetworkId", "sn", "sn-0123456789abcdef0")

	// secondarySubnetStates are the states a create waits for.
	secondarySubnetStates = awsapi.States{
		Done: []string{string(types.SecondarySubnetStateCreateComplete)},
		Failed: []string{
			string(types.SecondarySubnetStateCreateFailed),
			string(types.SecondarySubnetStateDeleteInProgress),
			string(types.SecondarySubnetStateDeleteFailed),
		},
	}
)

// SecondarySubnetAPI is the part of the EC2 client SecondarySubnet uses.
type SecondarySubnetAPI interface {
	CreateSecondarySubnet(ctx context.Context, params *awsec2.CreateSecondarySubnetInput, optFns ...func(*awsec2.Options)) (*awsec2.CreateSecondarySubnetOutput, error)
	DescribeSecondarySubnets(ctx context.Context, params *awsec2.DescribeSecondarySubnetsInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeSecondarySubnetsOutput, error)
	DeleteSecondarySubnet(ctx context.Context, params *awsec2.DeleteSecondarySubnetInput, optFns ...func(*awsec2.Options)) (*awsec2.DeleteSecondarySubnetOutput, error)
	CreateTags(ctx context.Context, params *awsec2.CreateTagsInput, optFns ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error)
	DeleteTags(ctx context.Context, params *awsec2.DeleteTagsInput, optFns ...func(*awsec2.Options)) (*awsec2.DeleteTagsOutput, error)
}

// SecondarySubnet serves AWS::EC2::SecondarySubnet, a subnet of an EC2 secondary network in one Availability Zone,
// made with CreateSecondarySubnet. Its identifier is SecondarySubnetId, which AWS assigns. The create takes the
// record's client token as its idempotency token, so a create sent again returns the first subnet. AWS has no call
// that changes a secondary subnet, so every property but Tags is create-only. Tags are set at create and changed with
// CreateTags and DeleteTags.
type SecondarySubnet struct {
	api SecondarySubnetAPI
}

// NewSecondarySubnet returns the handler for secondary subnets.
func NewSecondarySubnet(api SecondarySubnetAPI) *SecondarySubnet {
	return &SecondarySubnet{api: api}
}

// TypeName returns AWS::EC2::SecondarySubnet.
func (h *SecondarySubnet) TypeName() string {
	return secondarySubnetType
}

// Options returns how UCP uses the handler.
func (h *SecondarySubnet) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByResend,
		CreateVisibility: secondarySubnetVisibility,
	}
}

// invalidSecondarySubnet is the failure of a template value the handler can't send. It names the property and what
// it must be, never the value.
func invalidSecondarySubnet(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, secondarySubnetType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// checkSecondarySubnet rejects a template AWS wouldn't take, before any AWS call: a SecondaryNetworkId that isn't one,
// an Ipv4CidrBlock that isn't a block from /12 to /28 in its canonical form, and a template that sets both or neither
// of AvailabilityZone and AvailabilityZoneId.
func checkSecondarySubnet(properties map[string]any) error {
	if err := checkIDs(secondarySubnetType, properties, secondaryNetworkID); err != nil {
		return err
	}
	if err := requireIDs(secondarySubnetType, properties, secondaryNetworkID); err != nil {
		return err
	}
	cidr, ok := properties["Ipv4CidrBlock"].(string)
	if ok && cidr == "" {
		return awsapi.Empty("Ipv4CidrBlock", "set an IPv4 CIDR block, such as 10.0.0.0/24")
	}
	if prefix, err := netip.ParsePrefix(cidr); !ok || err != nil || !prefix.Addr().Is4() || prefix.Masked() != prefix || prefix.Bits() < 12 || prefix.Bits() > 28 {
		return invalidSecondarySubnet("Ipv4CidrBlock", "an IPv4 CIDR block from /12 to /28, with no bits set after the prefix, such as 10.0.0.0/24")
	}
	zones := 0
	for _, name := range []string{"AvailabilityZone", "AvailabilityZoneId"} {
		if value, ok := properties[name]; ok && value != nil {
			if s, ok := value.(string); !ok || s == "" {
				return awsapi.Empty(name, "set the Availability Zone's name, such as us-west-2a, or its ID, such as usw2-az1")
			}
			zones++
		}
	}
	if zones != 1 {
		return invalidSecondarySubnet("AvailabilityZone and AvailabilityZoneId", "set one, not both")
	}
	return checkSubnetTags(properties)
}

// checkSubnetTags rejects Tags AWS wouldn't take, before any AWS call: more than AWS allows, a key that is empty,
// longer than 128 characters, or starts with aws:, which AWS keeps for its own tags, and a value longer than 256
// characters. An update removes tags before it sets new ones, so a tag AWS rejected after the removal would lose the
// tag it replaces.
func checkSubnetTags(properties map[string]any) error {
	if err := awsapi.TagLimit(properties, secondarySubnetTagLimit, 0, "an EC2 secondary subnet"); err != nil {
		return err
	}
	list, _ := properties["Tags"].([]any)
	for _, item := range list {
		tag, _ := item.(map[string]any)
		key, keyOK := tag["Key"].(string)
		value, valueOK := tag["Value"].(string)
		switch {
		case !keyOK || key == "" || utf8.RuneCountInString(key) > 128:
			return invalidSecondarySubnet("Tags/*/Key", "from 1 to 128 characters")
		case strings.HasPrefix(strings.ToLower(key), "aws:"):
			return invalidSecondarySubnet("Tags/*/Key", "a key that doesn't start with aws:, which AWS keeps for its own tags")
		case !valueOK || utf8.RuneCountInString(value) > 256:
			return invalidSecondarySubnet("Tags/*/Value", "at most 256 characters")
		}
	}
	return nil
}

// Validate rejects a template AWS wouldn't take before UCP saves anything or calls AWS (see checkSecondarySubnet).
func (h *SecondarySubnet) Validate(properties map[string]any) error {
	return checkSecondarySubnet(properties)
}

// describe returns the subnet with the ID, or ErrNotFound when EC2 has none or it is deleted.
func (h *SecondarySubnet) describe(ctx context.Context, region string, id string) (*types.SecondarySubnet, error) {
	out, err := h.api.DescribeSecondarySubnets(ctx, &awsec2.DescribeSecondarySubnetsInput{SecondarySubnetIds: []string{id}}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, secondarySubnetNotFound)
	}
	for i, s := range out.SecondarySubnets {
		if aws.ToString(s.SecondarySubnetId) == id && s.State != types.SecondarySubnetStateDeleteComplete {
			return &out.SecondarySubnets[i], nil
		}
	}
	return nil, native.ErrNotFound
}

// secondarySubnetProperties returns the type's properties for the subnet.
func secondarySubnetProperties(s *types.SecondarySubnet) map[string]any {
	p := map[string]any{
		"SecondarySubnetId":    aws.ToString(s.SecondarySubnetId),
		"SecondarySubnetArn":   aws.ToString(s.SecondarySubnetArn),
		"SecondaryNetworkId":   aws.ToString(s.SecondaryNetworkId),
		"SecondaryNetworkType": string(s.SecondaryNetworkType),
		"OwnerId":              aws.ToString(s.OwnerId),
		"AvailabilityZone":     aws.ToString(s.AvailabilityZone),
		"AvailabilityZoneId":   aws.ToString(s.AvailabilityZoneId),
	}
	for _, block := range s.Ipv4CidrBlockAssociations {
		if cidr := aws.ToString(block.CidrBlock); cidr != "" {
			p["Ipv4CidrBlock"] = cidr
			break
		}
	}
	for k, v := range p {
		if v == "" {
			delete(p, k)
		}
	}
	if tags := awsapi.TagListOf(s.Tags); tags != nil {
		p["Tags"] = tags
	}
	return p
}

// Read returns the subnet's properties, or ErrNotFound when EC2 has no such subnet.
func (h *SecondarySubnet) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	s, err := h.describe(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return secondarySubnetProperties(s), nil
}

// Create creates the subnet with the record's client token, and returns its ID.
func (h *SecondarySubnet) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if !request.FromRecord {
		if err := checkSecondarySubnet(request.Properties); err != nil {
			return "", err
		}
	}
	input := &awsec2.CreateSecondarySubnetInput{
		SecondaryNetworkId: aws.String(awsapi.String(request.Properties, "SecondaryNetworkId")),
		Ipv4CidrBlock:      aws.String(awsapi.String(request.Properties, "Ipv4CidrBlock")),
		ClientToken:        aws.String(request.ClientToken),
	}
	if zone := awsapi.String(request.Properties, "AvailabilityZone"); zone != "" {
		input.AvailabilityZone = aws.String(zone)
	}
	if zone := awsapi.String(request.Properties, "AvailabilityZoneId"); zone != "" {
		input.AvailabilityZoneId = aws.String(zone)
	}
	if tags := awsapi.Tags(request.Properties); len(tags) > 0 {
		input.TagSpecifications = []types.TagSpecification{{ResourceType: types.ResourceTypeSecondarySubnet, Tags: awsapi.SDKTags[types.Tag](tags)}}
	}
	out, err := h.api.CreateSecondarySubnet(ctx, input, inRegion(request.Region))
	switch {
	case awsapi.HasCode(err, secondarySubnetMismatch) && !awsapi.Retried(err):
		return "", &native.Failure{
			Message: "an earlier create of this resource that UCP lost sent other values, such as other tags, and AWS keeps the first " +
				"create's values for its client token. Deploy the template the earlier create had, or delete the resource and deploy again: " + err.Error(),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	case err != nil:
		return "", awsapi.Rejected(err)
	case out.SecondarySubnet == nil || aws.ToString(out.SecondarySubnet.SecondarySubnetId) == "":
		return "", fmt.Errorf("AWS returned no secondary subnet ID for the create of an AWS resource of type %s", secondarySubnetType)
	}
	return aws.ToString(out.SecondarySubnet.SecondarySubnetId), nil
}

// Update changes the subnet's tags: it removes the tags Current has and Desired doesn't, then sets the ones Desired
// adds or changes. Every other property is create-only, so UCP rejects a change to one before it calls the handler.
func (h *SecondarySubnet) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := checkSubnetTags(request.Desired); err != nil {
		return err
	}
	set, remove := awsapi.TagChanges(awsapi.Tags(request.Current), awsapi.Tags(request.Desired))
	calls := []func() error{}
	if len(remove) > 0 {
		calls = append(calls, func() error {
			tags := []types.Tag{}
			for _, key := range remove {
				tags = append(tags, types.Tag{Key: aws.String(key)})
			}
			_, err := h.api.DeleteTags(ctx, &awsec2.DeleteTagsInput{Resources: []string{request.Identifier}, Tags: tags}, inRegion(request.Region))
			return err
		})
	}
	if len(set) > 0 {
		calls = append(calls, func() error {
			_, err := h.api.CreateTags(ctx, &awsec2.CreateTagsInput{Resources: []string{request.Identifier}, Tags: awsapi.SDKTags[types.Tag](set)}, inRegion(request.Region))
			return err
		})
	}
	return awsapi.Rejected(awsapi.NotFound(awsapi.Calls(calls...), secondarySubnetNotFound))
}

// Delete deletes the subnet. A subnet AWS is already deleting had a delete reach AWS before, so the delete succeeds,
// and one AWS is still creating gets 409.
func (h *SecondarySubnet) Delete(ctx context.Context, region string, identifier string) error {
	s, err := h.describe(ctx, region, identifier)
	if err != nil {
		if errors.Is(err, native.ErrNotFound) {
			return err
		}
		return readBeforeChange(err)
	}
	switch s.State {
	case types.SecondarySubnetStateDeleteInProgress:
		return nil
	case types.SecondarySubnetStateCreateInProgress:
		return secondarySubnetCreating(identifier)
	}
	_, err = h.api.DeleteSecondarySubnet(ctx, &awsec2.DeleteSecondarySubnetInput{SecondarySubnetId: aws.String(identifier)}, inRegion(region))
	if awsapi.HasCode(err, secondarySubnetBusy) && !awsapi.Retried(err) {
		// AWS's state changed since the read, such as by a delete outside Radius.
		if s, readErr := h.describe(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		} else if readErr == nil && s.State == types.SecondarySubnetStateDeleteInProgress {
			return nil
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, secondarySubnetNotFound))
}

// secondarySubnetCreating is the failure of a delete of a subnet AWS is still creating, which AWS can't take yet.
func secondarySubnetCreating(id string) error {
	return &native.Failure{
		Message:  fmt.Sprintf("AWS is still creating the secondary subnet %q. Delete again once it is created.", id),
		Conflict: true,
		Outcome:  native.OutcomeRejected,
	}
}

// List returns every secondary subnet in the region that isn't deleted.
func (h *SecondarySubnet) List(ctx context.Context, region string) ([]native.Resource, error) {
	out := []native.Resource{}
	pages := awsec2.NewDescribeSecondarySubnetsPaginator(h.api, &awsec2.DescribeSecondarySubnetsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for i, s := range page.SecondarySubnets {
			if s.State != types.SecondarySubnetStateDeleteComplete {
				out = append(out, native.Resource{Identifier: aws.ToString(s.SecondarySubnetId), Properties: secondarySubnetProperties(&page.SecondarySubnets[i])})
			}
		}
	}
	return out, nil
}

// Progress reads the subnet's state. A create waits for create-complete, an update of tags is done at once, and a
// delete waits until AWS no longer has the subnet.
func (h *SecondarySubnet) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	s, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := string(s.State)
	switch op {
	case native.OperationDelete:
		if s.State == types.SecondarySubnetStateDeleteFailed {
			return native.Progress{Done: true, State: state, Failure: &native.Failure{Message: fmt.Sprintf("AWS failed to delete the secondary subnet: %s", aws.ToString(s.StateReason))}}, nil
		}
		return native.Progress{State: state, Waiting: string(types.SecondarySubnetStateDeleteComplete)}, nil
	case native.OperationUpdate:
		return native.Progress{Done: true, State: state}, nil
	}
	progress := secondarySubnetStates.Progress(state)
	if progress.Failure != nil && aws.ToString(s.StateReason) != "" {
		progress.Failure.Message += ": " + aws.ToString(s.StateReason)
	}
	return progress, nil
}
