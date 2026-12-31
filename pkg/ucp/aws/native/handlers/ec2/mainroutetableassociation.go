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
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	mainRouteTableAssociationType = "AWS::EC2::MainRouteTableAssociation"

	// originalMainTag starts the key of the tag the handler puts on the route table that was the VPC's main route table
	// before a create: the key is originalMainTag, "/", and the resource's marker, such as
	// radius-original-main-route-table/radius-3f9a1c0b7d2e. Each resource has its own key, so two resources never
	// overwrite each other's tag. The value is the VPC's ID, such as vpc-0123456789abcdef0, until the resource makes a
	// route table main, and then the ID of the association its ReplaceRouteTableAssociation call returned, such as
	// rtbassoc-0123456789abcdef0. A delete makes the tagged route table the main route table again only while the VPC's
	// main association is the one the value names, and removes the tag. Newer versions must keep reading this key and
	// value, because the tag can outlive the version that put it there.
	originalMainTag = "radius-original-main-route-table"

	// mainAssociationNotFound is the code of an association EC2 doesn't have.
	mainAssociationNotFound = "InvalidAssociationID.NotFound"

	// mainConfirmReads and mainConfirmPause bound how long a change waits until DescribeRouteTables shows it, because
	// EC2's reads can lag its changes. mainLookReads bounds how long the handler reads again before it takes a route
	// table or a tag AWS doesn't show as missing.
	mainConfirmReads = 15
	mainConfirmPause = 2 * time.Second
	mainLookReads    = 5

	// mainCreateVisibility is how long after a create DescribeRouteTables may not show its tag
	// (native.Options.CreateVisibility). EC2's API is eventually consistent, and AWS doesn't say how long a tag takes
	// to show, so this is a margin, not a measurement.
	mainCreateVisibility = 30 * time.Second
)

var (
	_ native.Handler           = (*MainRouteTableAssociation)(nil)
	_ native.IdentifierEncoder = (*MainRouteTableAssociation)(nil)
	_ native.Validator         = (*MainRouteTableAssociation)(nil)

	mainVpcID        = idProperty("VpcId", "vpc", "vpc-0123456789abcdef0")
	mainRouteTableID = idProperty("RouteTableId", "rtb", "rtb-0123456789abcdef0")

	// mainMarker is the form of a marker: a name UCP generates from the create's client token (native.GenerateName).
	mainMarker = regexp.MustCompile(`^radius-[0-9a-f]{12}$`)
)

// markerKey returns the key of the tag of the resource with the marker.
func markerKey(marker string) string {
	return originalMainTag + "/" + marker
}

// markerOfKey returns the marker of a tag key the handler put on a route table, or "" for any other key.
func markerOfKey(key string) string {
	marker, ok := strings.CutPrefix(key, originalMainTag+"/")
	if !ok || !mainMarker.MatchString(marker) {
		return ""
	}
	return marker
}

// isMarkerKey reports whether key is originalMainTag, or starts with it and "/": the key of the tag of a resource of the
// type, or one only a person could have set. Either way, another resource may manage the VPC's main route table.
func isMarkerKey(key string) bool {
	return key == originalMainTag || strings.HasPrefix(key, originalMainTag+"/")
}

// MainRouteTableAPI is the part of the EC2 client MainRouteTableAssociation uses.
type MainRouteTableAPI interface {
	DescribeRouteTables(ctx context.Context, params *awsec2.DescribeRouteTablesInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error)
	ReplaceRouteTableAssociation(ctx context.Context, params *awsec2.ReplaceRouteTableAssociationInput, optFns ...func(*awsec2.Options)) (*awsec2.ReplaceRouteTableAssociationOutput, error)
	CreateTags(ctx context.Context, params *awsec2.CreateTagsInput, optFns ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error)
	DeleteTags(ctx context.Context, params *awsec2.DeleteTagsInput, optFns ...func(*awsec2.Options)) (*awsec2.DeleteTagsOutput, error)
}

// MainRouteTableAssociation serves AWS::EC2::MainRouteTableAssociation, which route table is the main route table of
// a VPC. A create makes the template's route table main with ReplaceRouteTableAssociation, an update replaces it
// again, and a delete makes the route table that was main before the create the main route table again.
//
// UCP's record keeps only the template and the identifier, so the handler keeps the original main route table in AWS:
// before its first change, the create tags the VPC's main route table with a key of its own (see originalMainTag),
// made from a marker UCP generates from the create's client token. The identifier is VpcId and the marker joined with
// "|". The handler trusts only its own key, so a create sent again finds the tag of its first attempt, in whatever VPC
// that attempt changed, and a tag another resource or a person put on a route table never decides which table a
// delete restores. A create that finds another such key on a route table of the VPC, before or right after it tags,
// gets 409 and leaves nothing behind, so two resources never manage one VPC's main route table. Once the resource
// makes a route table main, the value of its key records the association it set, so a delete restores the original
// only over the resource's own change, and an update or a delete that finds another such key gets 409. The resource
// exists while a route table of the VPC has its key, so a delete after the original was deleted, or its tag removed,
// changes nothing in AWS.
type MainRouteTableAssociation struct {
	api  MainRouteTableAPI
	wait awsapi.Pause
}

// NewMainRouteTableAssociation returns the handler for the main route table of a VPC.
func NewMainRouteTableAssociation(api MainRouteTableAPI) *MainRouteTableAssociation {
	return &MainRouteTableAssociation{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::EC2::MainRouteTableAssociation.
func (h *MainRouteTableAssociation) TypeName() string {
	return mainRouteTableAssociationType
}

// Options returns how UCP uses the handler.
func (h *MainRouteTableAssociation) Options() native.Options {
	return native.Options{
		List: native.ListRegion,
		// The create tags the original with a key made from the client token, so a create sent again finds it.
		Recovery:         native.RecoverByResend,
		CreateVisibility: mainCreateVisibility,
	}
}

// Identifier checks VpcId and Marker, so a value AWS wouldn't take is rejected before any AWS call, and returns them
// joined with "|", or "" when the properties don't set both, such as a template, which can't set Marker.
func (h *MainRouteTableAssociation) Identifier(properties map[string]any) (string, error) {
	if err := checkIDs(mainRouteTableAssociationType, properties, mainVpcID); err != nil {
		return "", err
	}
	vpc, marker := awsapi.String(properties, "VpcId"), awsapi.String(properties, "Marker")
	if marker != "" && !mainMarker.MatchString(marker) {
		return "", awsapi.Invalid(mainRouteTableAssociationType, "Marker", "a marker Radius made, such as radius-3f9a1c0b7d2e")
	}
	if vpc == "" || marker == "" {
		return "", nil
	}
	return vpc + "|" + marker, nil
}

// Validate rejects a template without both IDs, or with one AWS wouldn't take, before UCP saves anything or calls
// AWS. An `existing` lookup isn't a template, so it can leave RouteTableId out.
func (h *MainRouteTableAssociation) Validate(properties map[string]any) error {
	_, err := desiredTable(properties)
	return err
}

// splitMain returns the VPC and the marker of an identifier.
func (h *MainRouteTableAssociation) splitMain(identifier string) (string, string, error) {
	vpc, marker, _ := strings.Cut(identifier, "|")
	if checked, err := h.Identifier(map[string]any{"VpcId": vpc, "Marker": marker}); err != nil || checked != identifier {
		return "", "", invalidIdentifier(mainRouteTableAssociationType, identifier, "VpcId|Marker")
	}
	return vpc, marker, nil
}

// vpcRouting is what the handler reads of a VPC: its main route table, the association that makes it main, its route
// tables, the keys that start with originalMainTag on each route table that has one, and the value of each such key.
type vpcRouting struct {
	main        string
	association string
	tables      []string
	keys        map[string][]string
	values      map[string]string
}

// newVpcRouting returns a vpcRouting with nothing read yet.
func newVpcRouting() *vpcRouting {
	return &vpcRouting{tables: []string{}, keys: map[string][]string{}, values: map[string]string{}}
}

// setBy reports whether the VPC's main association is the one the marker's resource set, which the value of its key
// names (see originalMainTag). Another association means the resource never made a route table main, or something
// else changed the main route table since, such as another resource or a person.
func (r *vpcRouting) setBy(marker string) bool {
	return r.association != "" && r.values[markerKey(marker)] == r.association
}

// marked returns the route tables with the key of the marker, sorted.
func (r *vpcRouting) marked(marker string) []string {
	out := []string{}
	for table, keys := range r.keys {
		if slices.Contains(keys, markerKey(marker)) {
			out = append(out, table)
		}
	}
	slices.Sort(out)
	return out
}

// foreign returns the route tables with a key that starts with originalMainTag, other than the marker's, sorted.
func (r *vpcRouting) foreign(marker string) []string {
	out := []string{}
	for table, keys := range r.keys {
		if slices.ContainsFunc(keys, func(key string) bool { return key != markerKey(marker) }) {
			out = append(out, table)
		}
	}
	slices.Sort(out)
	return out
}

// original returns the one route table with the marker's key, "" when none has it, and a failure when more than one
// has it, which only a change outside Radius can cause, so the handler can't tell which is the original.
func (r *vpcRouting) original(vpc string, marker string) (string, error) {
	tables := r.marked(marker)
	switch len(tables) {
	case 0:
		return "", nil
	case 1:
		return tables[0], nil
	}
	return "", &native.Failure{
		Message: fmt.Sprintf("more than one route table of the VPC %q has the tag %s (%s), so UCP can't tell which was the main route table "+
			"before Radius changed it, and changed nothing. Remove the tag from every route table but the original one, then retry.", vpc, markerKey(marker), strings.Join(tables, ", ")),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// add adds a route table that DescribeRouteTables returned.
func (r *vpcRouting) add(table types.RouteTable) {
	id := aws.ToString(table.RouteTableId)
	r.tables = append(r.tables, id)
	for _, a := range table.Associations {
		if aws.ToBool(a.Main) {
			r.main, r.association = id, aws.ToString(a.RouteTableAssociationId)
		}
	}
	for _, t := range table.Tags {
		if key := aws.ToString(t.Key); isMarkerKey(key) {
			r.keys[id] = append(r.keys[id], key)
			r.values[key] = aws.ToString(t.Value)
		}
	}
}

// routeTables returns every route table that matches the filter.
func (h *MainRouteTableAssociation) routeTables(ctx context.Context, region string, filters ...types.Filter) ([]types.RouteTable, error) {
	out := []types.RouteTable{}
	pages := awsec2.NewDescribeRouteTablesPaginator(h.api, &awsec2.DescribeRouteTablesInput{Filters: filters})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		out = append(out, page.RouteTables...)
	}
	return out, nil
}

// routing reads the route tables of the VPC. It returns ErrNotFound when the VPC has no main route table, which
// means EC2 has no such VPC, because every VPC has one.
func (h *MainRouteTableAssociation) routing(ctx context.Context, region string, vpc string) (*vpcRouting, error) {
	tables, err := h.routeTables(ctx, region, filter("vpc-id", vpc))
	if err != nil {
		return nil, err
	}
	out := newVpcRouting()
	for _, table := range tables {
		out.add(table)
	}
	if out.main == "" {
		return nil, native.ErrNotFound
	}
	return out, nil
}

// look reads the VPC until found reports that a read shows what the caller needs, for up to mainLookReads reads, and
// returns the last read. EC2's reads can lag a change, so one read that doesn't show it doesn't mean AWS doesn't have
// it.
func (h *MainRouteTableAssociation) look(ctx context.Context, region string, vpc string, found func(*vpcRouting) bool) (*vpcRouting, error) {
	var r *vpcRouting
	var err error
	for i := range mainLookReads {
		if i > 0 {
			h.wait(ctx, mainConfirmPause)
		}
		if r, err = h.routing(ctx, region, vpc); err != nil || found(r) {
			return r, err
		}
	}
	return r, nil
}

// own returns the VPCs whose route tables have the marker's key, in the whole region, sorted. It reads again for up to
// mainLookReads reads while it finds none, because a read can lag the tag.
func (h *MainRouteTableAssociation) own(ctx context.Context, region string, marker string) ([]string, error) {
	for i := range mainLookReads {
		if i > 0 {
			h.wait(ctx, mainConfirmPause)
		}
		tables, err := h.routeTables(ctx, region, filter("tag-key", markerKey(marker)))
		if err != nil {
			return nil, err
		}
		vpcs := []string{}
		for _, table := range tables {
			if vpc := aws.ToString(table.VpcId); !slices.Contains(vpcs, vpc) {
				vpcs = append(vpcs, vpc)
			}
		}
		if len(vpcs) > 0 {
			slices.Sort(vpcs)
			return vpcs, nil
		}
	}
	return []string{}, nil
}

// mainProperties returns the type's properties for the VPC's routing.
func mainProperties(vpc string, marker string, original string, r *vpcRouting) map[string]any {
	p := map[string]any{"VpcId": vpc, "Marker": marker, "RouteTableId": r.main, "AssociationId": r.association}
	if original != "" {
		p["OriginalRouteTableId"] = original
	}
	return p
}

// Read returns the VPC's main route table, or ErrNotFound when EC2 has no such VPC, or no route table of it has the
// marker's key.
func (h *MainRouteTableAssociation) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	vpc, marker, err := h.splitMain(identifier)
	if err != nil {
		return nil, err
	}
	r, err := h.routing(ctx, region, vpc)
	if err != nil {
		return nil, err
	}
	tables := r.marked(marker)
	if len(tables) == 0 {
		return nil, native.ErrNotFound
	}
	original := ""
	if len(tables) == 1 {
		original = tables[0]
	}
	return mainProperties(vpc, marker, original, r), nil
}

// noVpc is the failure of a template whose VPC EC2 doesn't have.
func noVpc(vpc string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("AWS has no VPC %q. Set VpcId to an existing VPC.", vpc),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// replace makes the route table the main route table through the VPC's main association, and returns the association
// that makes it main. AWS keeps the association of a route table that is already main, so the handler sends it even
// when a read shows the table main, which may be a read that lags. When AWS no longer has the association, the VPC's
// main route table changed since the handler read it, such as by a change outside Radius, or by a change whose
// response was lost that a read doesn't show yet. The call then gets 409, and the next deploy reads the VPC again.
func (h *MainRouteTableAssociation) replace(ctx context.Context, region string, association string, table string) (string, error) {
	out, err := h.api.ReplaceRouteTableAssociation(ctx, &awsec2.ReplaceRouteTableAssociationInput{
		AssociationId: aws.String(association),
		RouteTableId:  aws.String(table),
	}, inRegion(region))
	switch {
	case awsapi.HasCode(err, mainAssociationNotFound) && !awsapi.Retried(err):
		return "", &native.Failure{
			Message:  fmt.Sprintf("the main route table of the VPC changed while UCP changed it, so UCP changed nothing more. Deploy again: %s", err.Error()),
			Conflict: true,
			Outcome:  native.OutcomeRejected,
		}
	case err != nil:
		return "", awsapi.Rejected(err)
	}
	return aws.ToString(out.NewAssociationId), nil
}

// tag puts the marker's key on the route table, with the value.
func (h *MainRouteTableAssociation) tag(ctx context.Context, region string, table string, marker string, value string) error {
	_, err := h.api.CreateTags(ctx, &awsec2.CreateTagsInput{
		Resources: []string{table},
		Tags:      []types.Tag{{Key: aws.String(markerKey(marker)), Value: aws.String(value)}},
	}, inRegion(region))
	return awsapi.Rejected(err)
}

// record makes association, the one the resource's replace returned, which made table the VPC's main route table, the
// value of the marker's key on the original, and reads until AWS shows both, so a later read never shows the new
// association without it. AWS took the replace, so a failed tag call is a partial failure.
func (h *MainRouteTableAssociation) record(ctx context.Context, region string, vpc string, marker string, original string, table string, association string) error {
	if err := h.tag(ctx, region, original, marker, association); err != nil {
		return partial(err)
	}
	return awsapi.Confirm(ctx, h.wait, mainConfirmReads, mainConfirmPause, fmt.Sprintf("the main route table of the VPC %q", vpc+"|"+marker),
		func(ctx context.Context) (map[string]any, error) {
			r, err := h.routing(ctx, region, vpc)
			if err != nil {
				return nil, err
			}
			return map[string]any{"RouteTableId": r.main, "Set": r.setBy(marker)}, nil
		},
		func(p map[string]any) bool { return p["RouteTableId"] == table && p["Set"] == true })
}

// partial returns err, the failure of a call after AWS applied an earlier call of the same change, as a partial failure.
func partial(err error) error {
	var failure *native.Failure
	if errors.As(err, &failure) {
		failure.Outcome = native.OutcomePartial
		return failure
	}
	return &native.Failure{Message: err.Error(), Throttled: awsapi.Throttled(err), Outcome: native.OutcomePartial}
}

// untag removes the marker's key from the route table.
func (h *MainRouteTableAssociation) untag(ctx context.Context, region string, table string, marker string) error {
	_, err := h.api.DeleteTags(ctx, &awsec2.DeleteTagsInput{
		Resources: []string{table},
		Tags:      []types.Tag{{Key: aws.String(markerKey(marker))}},
	}, inRegion(region))
	return awsapi.Rejected(err)
}

// confirm reads the resource until it shows shown.
func (h *MainRouteTableAssociation) confirm(ctx context.Context, region string, identifier string, shown func(map[string]any) bool) error {
	return awsapi.Confirm(ctx, h.wait, mainConfirmReads, mainConfirmPause, fmt.Sprintf("the main route table of the VPC %q", identifier),
		func(ctx context.Context) (map[string]any, error) { return h.Read(ctx, region, identifier) }, shown)
}

// destination reads the VPC until it shows the route table, so a route table AWS doesn't have, or one of another VPC,
// gets 400 before any change. A route table made moments before may not show at once.
func (h *MainRouteTableAssociation) destination(ctx context.Context, region string, vpc string, table string) (*vpcRouting, error) {
	r, err := h.look(ctx, region, vpc, func(r *vpcRouting) bool { return slices.Contains(r.tables, table) })
	switch {
	case errors.Is(err, native.ErrNotFound):
		return nil, err
	case err != nil:
		return nil, readBeforeChange(err)
	case !slices.Contains(r.tables, table):
		return nil, &native.Failure{
			Message:     fmt.Sprintf("AWS has no route table %q in the VPC %q. Set RouteTableId to a route table of the VPC.", table, vpc),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return r, nil
}

// foreignMarker is the failure of a change that finds another key that starts with originalMainTag on a route table of
// the VPC: another resource manages the VPC's main route table, or one left its tag behind, or a person set it. again
// is what the caller does once the tag is gone, such as deploy.
func foreignMarker(vpc string, tables []string, again string) *native.Failure {
	return &native.Failure{
		Message: fmt.Sprintf("the route table %s of the VPC %q has a %s tag of another resource, so another resource manages the VPC's main "+
			"route table, and UCP changed nothing. Delete that resource, or remove the tag if nothing manages the main route table, then %s again.",
			strings.Join(tables, ", "), vpc, originalMainTag, again),
		Conflict: true,
		Outcome:  native.OutcomeRejected,
	}
}

// desiredTable returns the RouteTableId properties set, or a rejected client failure when they set none.
func desiredTable(properties map[string]any) (string, error) {
	if err := checkIDs(mainRouteTableAssociationType, properties, mainVpcID, mainRouteTableID); err != nil {
		return "", err
	}
	if err := requireIDs(mainRouteTableAssociationType, properties, mainVpcID, mainRouteTableID); err != nil {
		return "", err
	}
	return awsapi.String(properties, "RouteTableId"), nil
}

// Create makes the template's route table the VPC's main route table and returns the identifier.
//
// First it looks for its own key in the whole region, reading again while it finds none, because a read can lag the
// tag, and then in the read of the VPC. When an earlier attempt of this create tagged a route table, it returns that
// VPC's identifier and changes nothing (see resume), so a create sent again never changes a second VPC: UCP then reads
// the resource and updates it to the template, and rejects a changed VpcId. A create a DELETE sends again (native.CreateRequest.FromRecord) and that finds
// no tag only tags the original (see createForDelete).
//
// Otherwise it checks the route table, tags the VPC's main route table with its key, and reads until AWS shows the
// tag, so a later read never shows the new main route table without it. It reads again for another resource's key,
// and when one is there, removes its own tag and gets 409, so of two creates for one VPC at once, at most one changes
// it. Once AWS takes the replace, it records the association the replace set as the value of its key (see record),
// which a delete needs to restore the original. When AWS rejects the replace for the association the read showed, so
// the original is still main, it removes its tag, so it leaves nothing behind.
func (h *MainRouteTableAssociation) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if !request.FromRecord {
		if err := h.Validate(request.Properties); err != nil {
			return "", err
		}
	}
	vpc, table := awsapi.String(request.Properties, "VpcId"), awsapi.String(request.Properties, "RouteTableId")
	marker := native.GenerateName(request.ClientToken)
	vpcs, err := h.own(ctx, request.Region, marker)
	switch {
	case err != nil:
		return "", readBeforeChange(err)
	case len(vpcs) > 1:
		return "", &native.Failure{
			Message:     fmt.Sprintf("route tables of more than one VPC (%s) have the tag %s, so UCP can't tell which VPC the create changed, and changed nothing. Remove the tag from all but one, then retry.", strings.Join(vpcs, ", "), markerKey(marker)),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	case len(vpcs) == 1 && request.FromRecord:
		return vpcs[0] + "|" + marker, nil
	case len(vpcs) == 1:
		r, err := h.routing(ctx, request.Region, vpcs[0])
		if errors.Is(err, native.ErrNotFound) {
			return vpcs[0] + "|" + marker, nil
		} else if err != nil {
			return "", readBeforeChange(err)
		}
		return h.resume(ctx, request.Region, vpcs[0], marker, r)
	}
	identifier := vpc + "|" + marker
	if request.FromRecord {
		return h.createForDelete(ctx, request.Region, vpc, marker)
	}
	r, err := h.destination(ctx, request.Region, vpc, table)
	if errors.Is(err, native.ErrNotFound) {
		return "", noVpc(vpc)
	} else if err != nil {
		return "", err
	}
	if len(r.marked(marker)) > 0 {
		// The reads of the whole region missed the tag of an earlier attempt that this read of the VPC shows.
		return h.resume(ctx, request.Region, vpc, marker, r)
	}
	if tables := r.foreign(marker); len(tables) > 0 {
		return "", foreignMarker(vpc, tables, "deploy")
	}
	original := r.main
	if err := h.tag(ctx, request.Region, original, marker, vpc); err != nil {
		return createdMain(identifier, err)
	}
	if err := h.confirm(ctx, request.Region, identifier, func(p map[string]any) bool { return p["OriginalRouteTableId"] == original }); err != nil {
		return identifier, err
	}
	if r, err = h.routing(ctx, request.Region, vpc); err != nil {
		return identifier, err
	}
	if tables := r.foreign(marker); len(tables) > 0 {
		return h.withdraw(ctx, request.Region, identifier, original, marker, foreignMarker(vpc, tables, "deploy"))
	}
	association, err := h.replace(ctx, request.Region, r.association, table)
	var failure *native.Failure
	switch {
	case err == nil:
		return identifier, h.record(ctx, request.Region, vpc, marker, original, table, association)
	case !errors.As(err, &failure) || failure.Outcome != native.OutcomeRejected:
		// AWS may have made the route table main, so the tag stays to restore the original.
		return identifier, err
	case failure.Conflict || r.main != original:
		// The main route table isn't the one the reads showed, so the tag stays to restore the original.
		failure.Outcome = native.OutcomePartial
		return identifier, failure
	}
	return h.withdraw(ctx, request.Region, identifier, original, marker, err)
}

// resume is a create sent again whose earlier attempt tagged a route table of the VPC, which r, a read of the VPC,
// shows. It returns the identifier and changes nothing, so UCP reads the resource and updates it to the template.
//
// When another resource's key is on a route table of the VPC too, such as when the earlier attempt stopped between its
// tag and its check for other resources' keys, and another create got past its own checks meanwhile, it gets 409, as
// that check would have, so UCP's update never changes the main route table over the other resource's. When the
// tagged route table is still main, the earlier attempt changed nothing else, so it removes its tag. Otherwise the
// earlier attempt or the other resource may have changed the main route table, so the tag stays to restore the
// original, and UCP keeps the identifier.
func (h *MainRouteTableAssociation) resume(ctx context.Context, region string, vpc string, marker string, r *vpcRouting) (string, error) {
	identifier := vpc + "|" + marker
	tables, foreign := r.marked(marker), r.foreign(marker)
	switch {
	case len(foreign) == 0:
		return identifier, nil
	case len(tables) == 1 && tables[0] == r.main:
		return h.withdraw(ctx, region, identifier, tables[0], marker, foreignMarker(vpc, foreign, "deploy"))
	}
	failure := foreignMarker(vpc, foreign, "deploy")
	failure.Outcome = native.OutcomePartial
	return identifier, failure
}

// createForDelete is the create a DELETE sends again when no earlier attempt tagged a route table: it only tags the
// VPC's main route table, as the original, and returns the identifier, which the delete then restores and untags. It
// changes no main route table, checks no route table the template named, which may be gone, and ignores other
// resources' tags, which its own key can't overwrite, so the DELETE of an interrupted create never fails for them.
// When EC2 has no such VPC, it returns the identifier, which reads as gone.
func (h *MainRouteTableAssociation) createForDelete(ctx context.Context, region string, vpc string, marker string) (string, error) {
	identifier := vpc + "|" + marker
	r, err := h.routing(ctx, region, vpc)
	if errors.Is(err, native.ErrNotFound) {
		return identifier, nil
	} else if err != nil {
		return "", readBeforeChange(err)
	}
	if err := h.tag(ctx, region, r.main, marker, vpc); err != nil {
		return createdMain(identifier, err)
	}
	return identifier, h.confirm(ctx, region, identifier, func(p map[string]any) bool { return p["OriginalRouteTableId"] == r.main })
}

// withdraw removes the tag of a create that changed nothing else, which failed with err, and returns err, so UCP keeps
// nothing. When the removal fails, it returns the identifier, so the next deploy or delete removes the tag.
func (h *MainRouteTableAssociation) withdraw(ctx context.Context, region string, identifier string, original string, marker string, err error) (string, error) {
	untagErr := h.untag(ctx, region, original, marker)
	if untagErr == nil {
		return "", err
	}
	return identifier, &native.Failure{
		Message: fmt.Sprintf("%s. Removing the tag %s from %s then failed, so the next deploy or delete removes it: %s",
			strings.TrimSuffix(err.Error(), "."), markerKey(marker), original, untagErr.Error()),
		Throttled: awsapi.Throttled(untagErr),
		Outcome:   native.OutcomePartial,
	}
}

// createdMain returns the result of a create whose tag call failed with err: no identifier when AWS rejected it, so
// UCP keeps nothing, and the identifier otherwise, because AWS may have tagged the route table.
func createdMain(identifier string, err error) (string, error) {
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected {
		return "", err
	}
	return identifier, err
}

// Update makes the template's route table the VPC's main route table, and records the association it set, as a create
// does. When another key that starts with originalMainTag is on a route table of the VPC, another resource may manage
// the VPC's main route table, such as one whose create got past its checks while an earlier attempt of this one
// stopped, so it gets 409 and changes nothing.
func (h *MainRouteTableAssociation) Update(ctx context.Context, request native.UpdateRequest) error {
	vpc, marker, err := h.splitMain(request.Identifier)
	if err != nil {
		return err
	}
	table, err := desiredTable(request.Desired)
	if err != nil {
		return err
	}
	r, err := h.destination(ctx, request.Region, vpc, table)
	if err != nil {
		return err
	}
	original, err := r.original(vpc, marker)
	if err != nil {
		return err
	} else if original == "" {
		return native.ErrNotFound
	}
	if tables := r.foreign(marker); len(tables) > 0 {
		return foreignMarker(vpc, tables, "deploy")
	}
	association, err := h.replace(ctx, request.Region, r.association, table)
	if err != nil {
		return err
	}
	return h.record(ctx, request.Region, vpc, marker, original, table, association)
}

// Delete makes the route table with the marker's key the VPC's main route table again, and removes the tag. It
// restores the original only while the VPC's main association is the one the resource set (see vpcRouting.setBy), or
// the original is main, which the replace leaves as it is. Otherwise the resource never made a route table main, such
// as a create that failed before its replace, or something else changed the main route table since, so it removes only
// the tag and leaves the main route table as it is. When it would restore the original and another key that starts
// with originalMainTag is on a route table of the VPC, it gets 409 and changes nothing, so it never changes the main
// route table over another resource's. It reads again before it takes a tag AWS doesn't show as gone, or an
// association it doesn't show as the resource's, because the read may lag a change. It returns ErrNotFound when EC2
// has no such VPC, or no route table of it has the key, such as when the original was deleted, so it changes nothing
// in AWS.
func (h *MainRouteTableAssociation) Delete(ctx context.Context, region string, identifier string) error {
	vpc, marker, err := h.splitMain(identifier)
	if err != nil {
		return err
	}
	r, err := h.look(ctx, region, vpc, func(r *vpcRouting) bool {
		tables := r.marked(marker)
		return len(tables) > 0 && (r.setBy(marker) || slices.Contains(tables, r.main))
	})
	if errors.Is(err, native.ErrNotFound) {
		return err
	} else if err != nil {
		return readBeforeChange(err)
	}
	original, err := r.original(vpc, marker)
	if err != nil {
		return err
	} else if original == "" {
		return native.ErrNotFound
	}
	restore := r.main == original || r.setBy(marker)
	if tables := r.foreign(marker); restore && r.main != original && len(tables) > 0 {
		return foreignMarker(vpc, tables, "delete")
	}
	if restore {
		if _, err := h.replace(ctx, region, r.association, original); err != nil {
			return err
		}
	}
	err = h.untag(ctx, region, original, marker)
	if err != nil && restore {
		return partial(err)
	}
	return err
}

// List returns every resource of the type in the region: each route table with the key of a marker.
func (h *MainRouteTableAssociation) List(ctx context.Context, region string) ([]native.Resource, error) {
	tables, err := h.routeTables(ctx, region)
	if err != nil {
		return nil, err
	}
	vpcs := map[string]*vpcRouting{}
	for _, table := range tables {
		vpc := aws.ToString(table.VpcId)
		if vpcs[vpc] == nil {
			vpcs[vpc] = newVpcRouting()
		}
		vpcs[vpc].add(table)
	}
	out := []native.Resource{}
	for _, vpc := range slices.Sorted(maps.Keys(vpcs)) {
		r := vpcs[vpc]
		markers := []string{}
		for _, keys := range r.keys {
			for _, key := range keys {
				if marker := markerOfKey(key); marker != "" && !slices.Contains(markers, marker) {
					markers = append(markers, marker)
				}
			}
		}
		slices.Sort(markers)
		for _, marker := range markers {
			if r.main == "" {
				break
			}
			original, _ := r.original(vpc, marker)
			out = append(out, native.Resource{Identifier: vpc + "|" + marker, Properties: mainProperties(vpc, marker, original, r)})
		}
	}
	return out, nil
}

// Progress reads the resource. A create and an update read until AWS shows their change in their start call, so they
// are done once AWS has the tag, and a delete is done once no route table has it.
func (h *MainRouteTableAssociation) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if _, err := h.Read(ctx, region, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "marked", Waiting: "restored"}, nil
	}
	return native.Progress{Done: true}, nil
}
