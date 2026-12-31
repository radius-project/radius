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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// mainTestToken is the client token of the creates of the tests, and mainTestMarker the marker it makes.
const mainTestToken = "11111111-2222-3333-4444-555555555555"

var (
	mainTestMarker = native.GenerateName(mainTestToken)
	mainTestID     = mainTestVpc + "|" + mainTestMarker
)

// mainProps returns the template that makes table the main route table of mainTestVpc.
func mainProps(table string) map[string]any {
	return map[string]any{"VpcId": mainTestVpc, "RouteTableId": table}
}

// noPause is an awsapi.Pause that doesn't wait.
func noPause(context.Context, time.Duration) {}

// newMainHandler returns a handler with a fake API that has the fake's VPCs.
func newMainHandler() (*MainRouteTableAssociation, *mainFake) {
	store := awsfake.NewCloudControl()
	addVpcs(store)
	api := newMainFake(store)
	h := NewMainRouteTableAssociation(api)
	h.wait = noPause
	return h, api
}

func Test_Suite_MainRouteTableAssociation(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    mainRouteTableAssociationType,
		Schema:      handWrittenSchema(t, "aws-ec2-mainroutetableassociation.json"),
		Metadata:    handWrittenSchema(t, "aws-ec2-mainroutetableassociation.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addVpcs(store)
			h := NewMainRouteTableAssociation(newMainFake(store))
			h.wait = noPause
			return h
		},
		Properties:       mainProps(mainTestTable),
		Changed:          mainProps(mainTestChanged),
		CreateOnlyChange: map[string]any{"VpcId": mainTestOtherVpc, "RouteTableId": mainTestForeign},
		IdentifierProperties: func(identifier string) map[string]any {
			vpc, marker, _ := strings.Cut(identifier, "|")
			return map[string]any{"VpcId": vpc, "Marker": marker}
		},
		Invalid: []map[string]any{
			mainProps("subnet-0123456789abcdef0"),
			mainProps("rtb-0123"),
			mainProps("RTB-0000000000000000B"),
			{"VpcId": "vpc-1", "RouteTableId": mainTestTable},
			{"VpcId": mainTestVpc, "RouteTableId": 5},
			{"VpcId": mainTestVpc},
		},
		EmptyRejected: []string{"VpcId", "RouteTableId"},
		// Someone makes another route table main in the console between deploys.
		ChangedOutside: &nativetest.ChangedOutside{
			Properties: mainProps(mainTestTable),
			Change: func(stored map[string]any) map[string]any {
				return with(stored, map[string]any{"RouteTableId": mainTestChanged})
			},
			Restored: func(stored map[string]any) bool { return stored["RouteTableId"] == mainTestTable },
		},
		API: mainRouteTableAPI,
	})
}

// requireMainFailure requires err to be a failure with the outcome and client error, and returns its message.
func requireMainFailure(t *testing.T, err error, outcome native.Outcome, client bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
	return failure.Message
}

// requireMainFailureOutcome requires err to be a failure and returns its outcome.
func requireMainFailureOutcome(t *testing.T, err error) native.Outcome {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	return failure.Outcome
}

// mainOf returns the main route table of the VPC, as the fake has it now.
func mainOf(api *mainFake, vpc string) string {
	return api.store.Resource(vpcMainStoreType, vpc)["RouteTableId"].(string)
}

// markerOf returns the markers whose keys the route table has, as the fake has it now, joined with ",", or "".
func markerOf(api *mainFake, table string) string {
	markers := []string{}
	for key := range tagsOf(api.store.Resource(routeTableStoreType, table)) {
		if marker := markerOfKey(key); marker != "" {
			markers = append(markers, marker)
		}
	}
	slices.Sort(markers)
	return strings.Join(markers, ",")
}

// tagInput returns the call that tags the route table, a table of mainTestVpc, with the marker's key.
func tagInput(table string, marker string) *awsec2.CreateTagsInput {
	return rawTag(table, markerKey(marker), mainTestVpc)
}

// rawTag returns the call that tags the route table with the key and value.
func rawTag(table string, key string, value string) *awsec2.CreateTagsInput {
	return &awsec2.CreateTagsInput{Resources: []string{table}, Tags: []types.Tag{{Key: aws.String(key), Value: aws.String(value)}}}
}

// settle reads the fake until its reads show every change.
func settle(api *mainFake) {
	for range max(tagLagReads, mainLagReads) {
		_, _ = api.DescribeRouteTables(context.Background(), &awsec2.DescribeRouteTablesInput{}, inRegion(testRegion))
	}
}

// requireGone waits until the resource reads as gone, as a delete's progress does.
func requireGone(t *testing.T, h *MainRouteTableAssociation, identifier string) {
	t.Helper()
	for range tagLagReads + 1 {
		if _, err := h.Progress(t.Context(), testRegion, identifier, native.OperationDelete); errors.Is(err, native.ErrNotFound) {
			return
		}
	}
	require.Fail(t, "the resource still reads as there")
}

// Test_MainRouteTableAssociation_Restores checks that a delete makes the route table that was main before the create
// the main route table again, through later changes, and removes the tag.
func Test_MainRouteTableAssociation_Restores(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	require.Equal(t, mainTestID, id)
	properties, err := h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	require.Equal(t, mainTestTable, properties["RouteTableId"])
	require.Equal(t, mainTestOriginal, properties["OriginalRouteTableId"])
	require.Equal(t, mainTestMarker, properties["Marker"])
	progress, err := h.Progress(ctx, testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	require.NoError(t, h.Update(ctx, updateRequest(t, id, properties, mainProps(mainTestChanged))))
	require.Equal(t, mainTestChanged, mainOf(api, mainTestVpc))
	require.Equal(t, 3, api.calls["CreateTags"], "the original is tagged once, and the tag's value then records each association the resource set")

	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
	require.Empty(t, markerOf(api, mainTestOriginal))
	requireGone(t, h, id)
	require.ErrorIs(t, h.Delete(ctx, testRegion, id), native.ErrNotFound, "a second delete finds nothing to restore")
	require.ErrorIs(t, h.Update(ctx, updateRequest(t, id, properties, mainProps(mainTestTable))), native.ErrNotFound)
}

// Test_MainRouteTableAssociation_AlreadyMain checks a create for a VPC whose main route table is already the
// template's: it holds the VPC with its tag, so no other resource can take it, and a delete only removes the tag.
func Test_MainRouteTableAssociation_AlreadyMain(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(mainProps(mainTestOriginal)))
	require.NoError(t, err)
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal))
	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
	require.Empty(t, markerOf(api, mainTestOriginal))
}

// Test_MainRouteTableAssociation_UntrustedTag checks that the handler never acts on a tag it didn't write: a create
// that finds the tag with another value, another resource's marker or a value a person set, gets 409 and changes
// nothing, and a delete ignores it.
func Test_MainRouteTableAssociation_UntrustedTag(t *testing.T) {
	ctx := t.Context()
	for _, key := range []string{markerKey("radius-0123456789ab"), originalMainTag, originalMainTag + "/keep"} {
		h, api := newMainHandler()
		_, err := api.CreateTags(ctx, rawTag(mainTestChanged, key, "keep"), inRegion(testRegion))
		require.NoError(t, err)
		settle(api)
		id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
		require.Empty(t, id)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.Conflict)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.Contains(t, failure.Message, mainTestChanged)
		require.Equal(t, 1, api.calls["CreateTags"], "the handler tags nothing")
		require.Zero(t, api.calls["ReplaceRouteTableAssociation"])
		require.Equal(t, "keep", tagsOf(api.store.Resource(routeTableStoreType, mainTestChanged))[key], "the tag stays as it was")

		require.ErrorIs(t, h.Delete(ctx, testRegion, mainTestID), native.ErrNotFound, "a delete never restores a table another tag names")
		require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
		require.Zero(t, api.calls["DeleteTags"])
	}
}

// Test_MainRouteTableAssociation_LostReplace checks a create whose replace took effect but whose response was lost,
// followed at once by a DELETE: reads still show the original main route table, which a delete must not take as
// already restored. The delete gets 409. The create never learned the association it set, so it can't tell that it
// made the route table main, rather than something else, and the next delete removes only its tag.
func Test_MainRouteTableAssociation_LostReplace(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	api.failer.FailOn(1, errors.New("connection reset"), true)
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Error(t, err)
	require.Equal(t, mainTestID, id, "AWS may have changed the main route table")
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))

	err = h.Delete(ctx, testRegion, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure, "a read that lags shows the original main, whose association AWS no longer has")
	require.True(t, failure.Conflict)
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal), "the tag stays")

	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc), "the delete leaves a main route table it can't tell it set")
	require.Empty(t, markerOf(api, mainTestOriginal))
	require.Equal(t, 2, api.calls["ReplaceRouteTableAssociation"], "the create's replace, and the first delete's, which AWS rejected")
}

// Test_MainRouteTableAssociation_Resend checks that a create sent again with the same client token finds the tag of
// its first attempt and changes nothing, so UCP's update makes the template's route table main, and that a delete
// reads again before it takes a tag reads don't show yet as gone.
func Test_MainRouteTableAssociation_Resend(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	api.failer.FailOn(1, errors.New("connection reset"), false)
	_, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Error(t, err)
	require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc), "the replace never reached AWS")

	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	require.Equal(t, mainTestID, id)
	require.Equal(t, 1, api.calls["CreateTags"])
	require.Equal(t, 1, api.calls["ReplaceRouteTableAssociation"], "the resend sends nothing")
	properties, err := h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	require.NoError(t, h.Update(ctx, updateRequest(t, id, properties, mainProps(mainTestTable))))
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))

	h, api = newMainHandler()
	_, err = api.CreateTags(ctx, tagInput(mainTestOriginal, mainTestMarker), inRegion(testRegion))
	require.NoError(t, err)
	require.NoError(t, h.Delete(ctx, testRegion, mainTestID), "the delete reads until AWS shows the tag")
	require.Empty(t, markerOf(api, mainTestOriginal))
}

// Test_MainRouteTableAssociation_ResendLagging checks a create sent again right after its first attempt made the
// template's route table main, while reads don't show the first attempt's tag yet: the handler reads again, finds
// it, and never takes the template's route table, which is main now, as the original.
func Test_MainRouteTableAssociation_ResendLagging(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	api.failer.FailOn(1, errors.New("connection reset"), true)
	_, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Error(t, err)
	settle(api)
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))

	lagging := &laggingOwn{mainFake: api, hide: mainLookReads - 1}
	h = NewMainRouteTableAssociation(lagging)
	h.wait = noPause
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	require.Equal(t, mainTestID, id)
	require.Equal(t, 1, api.calls["CreateTags"], "the handler tags nothing more")
	require.Empty(t, markerOf(api, mainTestTable), "the main route table isn't taken as the original")

	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc), "the first attempt's response was lost, so nothing shows it set the main route table")
	require.Empty(t, markerOf(api, mainTestOriginal))
}

// laggingOwn is the fake with reads that leave out every route table's marker keys for the first hide reads.
type laggingOwn struct {
	*mainFake
	hide int
}

func (l *laggingOwn) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	out, err := l.mainFake.DescribeRouteTables(ctx, in, opts...)
	if err != nil || l.hide <= 0 {
		return out, err
	}
	l.hide--
	keep := []types.RouteTable{}
	for _, t := range out.RouteTables {
		t.Tags = slices.DeleteFunc(slices.Clone(t.Tags), func(tag types.Tag) bool { return isMarkerKey(aws.ToString(tag.Key)) })
		if !slices.ContainsFunc(in.Filters, func(f types.Filter) bool { return aws.ToString(f.Name) == "tag-key" }) {
			keep = append(keep, t)
		}
	}
	out.RouteTables = keep
	return out, nil
}

// Test_MainRouteTableAssociation_ResendOtherVpc checks that a create sent again with another VpcId, after its first
// attempt changed the first VPC, returns the first VPC's identifier and changes nothing in the second VPC, so UCP
// rejects the changed VpcId instead of a second VPC changing.
func Test_MainRouteTableAssociation_ResendOtherVpc(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	api.failer.FailOn(1, errors.New("connection reset"), true)
	_, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Error(t, err)

	id, err := h.Create(ctx, createRequest(map[string]any{"VpcId": mainTestOtherVpc, "RouteTableId": mainTestForeign}))
	require.NoError(t, err)
	require.Equal(t, mainTestID, id, "the first attempt's VPC")
	require.Empty(t, markerOf(api, mainTestForeign))
	require.Equal(t, 1, api.calls["CreateTags"])
	require.Equal(t, 1, api.calls["ReplaceRouteTableAssociation"])

	// Route tables of two VPCs with the key only a change outside Radius makes: the create can't tell which it changed.
	_, err = api.CreateTags(ctx, rawTag(mainTestForeign, markerKey(mainTestMarker), mainTestOtherVpc), inRegion(testRegion))
	require.NoError(t, err)
	settle(api)
	_, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), mainTestVpc+", "+mainTestOtherVpc)
}

// Test_MainRouteTableAssociation_DeleteAfterDestinationGone checks the DELETE of an interrupted create whose route
// table was deleted since: the create the DELETE sends again finds the first attempt's tag without checking the route
// table, so the delete restores the original and removes the tag. Without a tag, it tags the original only, so the
// delete has a resource to remove, even with another resource's tag in the VPC.
func Test_MainRouteTableAssociation_DeleteAfterDestinationGone(t *testing.T) {
	ctx := t.Context()
	h, api := newMainHandler()
	api.failer.FailOn(1, errors.New("connection reset"), false)
	_, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Error(t, err)
	api.store.Remove(routeTableStoreType, mainTestTable)

	request := createRequest(mainProps(mainTestTable))
	request.FromRecord = true
	id, err := h.Create(ctx, request)
	require.NoError(t, err)
	require.Equal(t, mainTestID, id)
	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Empty(t, markerOf(api, mainTestOriginal), "the tag that blocked new deploys is gone")
	require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))

	h, api = newMainHandler()
	api.store.Remove(routeTableStoreType, mainTestTable)
	_, err = api.CreateTags(ctx, rawTag(mainTestChanged, markerKey("radius-0123456789ab"), mainTestVpc), inRegion(testRegion))
	require.NoError(t, err)
	settle(api)
	id, err = h.Create(ctx, request)
	require.NoError(t, err)
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal))
	require.Zero(t, api.calls["ReplaceRouteTableAssociation"], "a create for a delete changes no main route table")
	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Empty(t, markerOf(api, mainTestOriginal))
	require.Equal(t, "radius-0123456789ab", markerOf(api, mainTestChanged), "the other resource's tag stays")

	settle(api)
	request.Properties = map[string]any{"VpcId": "vpc-0123456789abcdef0", "RouteTableId": mainTestTable}
	id, err = h.Create(ctx, request)
	require.NoError(t, err, "a VPC EC2 doesn't have has nothing to tag")
	_, err = h.Read(ctx, testRegion, id)
	require.ErrorIs(t, err, native.ErrNotFound)

	api.errs["DescribeRouteTables"] = fault("RequestLimitExceeded")
	_, err = h.createForDelete(ctx, testRegion, mainTestVpc, mainTestMarker)
	require.Equal(t, native.OutcomeRejected, requireMainFailureOutcome(t, err))
	delete(api.errs, "DescribeRouteTables")
	api.errs["CreateTags"] = &native.Failure{Message: "denied", ClientError: true, Outcome: native.OutcomeRejected}
	id, err = h.createForDelete(ctx, testRegion, mainTestVpc, mainTestMarker)
	require.Empty(t, id)
	require.Error(t, err)
}

// Test_MainRouteTableAssociation_Concurrent checks two creates for one VPC at once, by two aliases, whose reads and
// tags interleave: each has its own key, so neither overwrites the other's tag, at most one changes the VPC's main
// route table, and every create that gets 409 leaves nothing behind.
func Test_MainRouteTableAssociation_Concurrent(t *testing.T) {
	ctx := t.Context()
	second := native.CreateRequest{Region: testRegion, Properties: mainProps(mainTestChanged), ClientToken: "22222222-2222-3333-4444-555555555555"}
	secondMarker := native.GenerateName(second.ClientToken)
	for name, before := range map[string]bool{"the second runs before the first tags": true, "the second runs right after the first tags": false} {
		t.Run(name, func(t *testing.T) {
			_, api := newMainHandler()
			other := NewMainRouteTableAssociation(api)
			other.wait = noPause
			var otherID string
			var otherErr error
			first := NewMainRouteTableAssociation(&interleaved{mainFake: api, before: before, run: func() {
				otherID, otherErr = other.Create(ctx, second)
			}})
			first.wait = noPause
			id, err := first.Create(ctx, createRequest(mainProps(mainTestTable)))
			settle(api)

			succeeded := 0
			for _, result := range []struct {
				id     string
				err    error
				marker string
			}{{id, err, mainTestMarker}, {otherID, otherErr, secondMarker}} {
				if result.err == nil {
					succeeded++
					require.Contains(t, markerOf(api, mainTestOriginal), result.marker, "the winner's tag is intact")
					continue
				}
				var failure *native.Failure
				require.ErrorAs(t, result.err, &failure)
				require.True(t, failure.Conflict, failure.Message)
				require.Empty(t, result.id)
				require.NotContains(t, markerOf(api, mainTestOriginal), result.marker, "a create that got 409 removed its tag")
			}
			require.LessOrEqual(t, succeeded, 1)
			if succeeded == 0 {
				require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
			}
			if before {
				require.NoError(t, otherErr, "the second saw no tag, and ran to the end before the first tagged")
				require.Equal(t, mainTestChanged, mainOf(api, mainTestVpc))
			}
		})
	}
}

// interleaved is the fake for a create during which run runs another create: before the create's tag call when
// before is true, and right after it otherwise.
type interleaved struct {
	*mainFake
	before bool
	run    func()
}

func (i *interleaved) CreateTags(ctx context.Context, in *awsec2.CreateTagsInput, opts ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error) {
	if i.before {
		i.run()
	}
	out, err := i.mainFake.CreateTags(ctx, in, opts...)
	if !i.before {
		i.run()
	}
	return out, err
}

// Test_MainRouteTableAssociation_Destination checks that a route table AWS doesn't have, or one of another VPC, gets
// 400 before the handler tags anything, and that a replace AWS rejects after the tag removes it again.
func Test_MainRouteTableAssociation_Destination(t *testing.T) {
	ctx := t.Context()
	for _, table := range []string{mainTestForeign, "rtb-0123456789abcdef0"} {
		h, api := newMainHandler()
		_, err := h.Create(ctx, createRequest(mainProps(table)))
		require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), "Set RouteTableId to a route table of the VPC")
		_, err = h.Create(ctx, createRequest(map[string]any{"VpcId": "vpc-0123456789abcdef0", "RouteTableId": table}))
		require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), "AWS has no VPC")
		require.Zero(t, api.calls["CreateTags"])
		err = h.Update(ctx, updateRequest(t, mainTestID, mainProps(mainTestTable), mainProps(table)))
		_ = requireMainFailure(t, err, native.OutcomeRejected, true)
	}

	rejected := &native.Failure{Message: "InvalidParameterValue", ClientError: true, Outcome: native.OutcomeRejected}
	h, api := newMainHandler()
	api.errs["ReplaceRouteTableAssociation"] = rejected
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Empty(t, id)
	require.Equal(t, rejected, err)
	require.Empty(t, markerOf(api, mainTestOriginal), "the create removes the tag it wrote")

	// The next deploy creates with a new client token.
	request := createRequest(mainProps(mainTestTable))
	request.ClientToken = "22222222-2222-3333-4444-555555555555"
	api.errs["DeleteTags"] = errors.New("connection reset")
	id, err = h.Create(ctx, request)
	require.Equal(t, mainTestVpc+"|"+native.GenerateName(request.ClientToken), id, "the tag may still be there")
	require.Equal(t, native.OutcomePartial, requireMainFailureOutcome(t, err))

	h, api = newMainHandler()
	api.errs["ReplaceRouteTableAssociation"] = errors.New("connection reset")
	id, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, mainTestID, id)
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the route table main")
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal), "the tag stays to restore the original")

	// Someone changes the main route table right after the tag, and AWS rejects the replace: the tag stays.
	_, api = newMainHandler()
	changing := &interleaved{mainFake: api, run: func() {
		_, err := api.ReplaceRouteTableAssociation(ctx, &awsec2.ReplaceRouteTableAssociationInput{AssociationId: aws.String("rtbassoc-00000000000000001"), RouteTableId: aws.String(mainTestChanged)}, inRegion(testRegion))
		require.NoError(t, err)
		api.errs["ReplaceRouteTableAssociation"] = rejected
	}}
	h = NewMainRouteTableAssociation(changing)
	h.wait = noPause
	_, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, native.OutcomePartial, requireMainFailureOutcome(t, err))
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal))
}

// Test_MainRouteTableAssociation_Ambiguous checks that a VPC with more than one route table with the resource's
// key, which only a change outside Radius causes, gets 400 before any change.
func Test_MainRouteTableAssociation_Ambiguous(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	for _, table := range []string{mainTestOriginal, mainTestChanged} {
		_, err := api.CreateTags(ctx, tagInput(table, mainTestMarker), inRegion(testRegion))
		require.NoError(t, err)
	}
	settle(api)
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err, "a resend finds its VPC and changes nothing")
	require.Equal(t, mainTestID, id)
	require.Contains(t, requireMainFailure(t, h.Delete(ctx, testRegion, mainTestID), native.OutcomeRejected, true), mainTestOriginal+", "+mainTestChanged)
	_ = requireMainFailure(t, h.Update(ctx, updateRequest(t, mainTestID, mainProps(mainTestOriginal), mainProps(mainTestTable))), native.OutcomeRejected, true)
	require.Zero(t, api.calls["ReplaceRouteTableAssociation"])

	properties, err := h.Read(ctx, testRegion, mainTestID)
	require.NoError(t, err)
	require.NotContains(t, properties, "OriginalRouteTableId", "a read can't tell which is the original")
}

// Test_MainRouteTableAssociation_Errors checks how the handler reports AWS's errors and identifiers it can't use.
func Test_MainRouteTableAssociation_Errors(t *testing.T) {
	ctx := t.Context()
	h, api := newMainHandler()
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)

	api.errs["DescribeRouteTables"] = fault("RequestLimitExceeded")
	_, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, native.OutcomeRejected, requireMainFailureOutcome(t, err), "a read before any change changed nothing")
	require.Equal(t, native.OutcomeRejected, requireMainFailureOutcome(t, h.Delete(ctx, testRegion, id)))
	_, err = h.List(ctx, testRegion)
	require.ErrorContains(t, err, "RequestLimitExceeded")
	_, err = h.Read(ctx, testRegion, id)
	require.False(t, errors.As(err, new(*native.Failure)), "a read keeps AWS's error, so a throttle never fails an operation")
	delete(api.errs, "DescribeRouteTables")

	h2, api2 := newMainHandler()
	api2.errs["CreateTags"] = errors.New("connection reset")
	id2, err := h2.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, mainTestID, id2, "AWS may have tagged the route table")
	require.Error(t, err)
	api2.errs["CreateTags"] = &native.Failure{Message: "denied", ClientError: true, Outcome: native.OutcomeRejected}
	id2, err = h2.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Empty(t, id2)
	require.Error(t, err)

	api.errs["DeleteTags"] = errors.New("connection reset")
	require.Equal(t, native.OutcomePartial, requireMainFailureOutcome(t, h.Delete(ctx, testRegion, id)), "the restore took effect")
	api.errs["DeleteTags"] = &native.Failure{Message: "denied", ClientError: true, Outcome: native.OutcomeRejected}
	_, err = h.Read(ctx, testRegion, id)
	require.NoError(t, err, "a read that lags the restore passes")
	require.Equal(t, native.OutcomePartial, requireMainFailureOutcome(t, h.Delete(ctx, testRegion, id)))

	for _, bad := range []string{"", mainTestVpc, mainTestVpc + "|x", "|" + mainTestMarker, mainTestID + "|x"} {
		_, err := h.Read(ctx, testRegion, bad)
		_ = requireMainFailure(t, err, native.OutcomeRejected, true)
		_ = requireMainFailure(t, h.Delete(ctx, testRegion, bad), native.OutcomeRejected, true)
		_ = requireMainFailure(t, h.Update(ctx, updateRequest(t, bad, mainProps(mainTestTable), mainProps(mainTestTable))), native.OutcomeRejected, true)
	}
	_, err = h.Read(ctx, testRegion, "vpc-0123456789abcdef0|"+mainTestMarker)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(ctx, testRegion, "vpc-0123456789abcdef0|"+mainTestMarker), native.ErrNotFound, "EC2 has no such VPC")
	_, err = h.Identifier(map[string]any{"VpcId": "vpc-1"})
	_ = requireMainFailure(t, err, native.OutcomeRejected, true)
	err = h.Update(ctx, updateRequest(t, id, mainProps(mainTestTable), mainProps("")))
	require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), "RouteTableId can't be empty")

	request := createRequest(mainProps(mainTestChanged))
	request.FromRecord = true
	request.ClientToken = "22222222-2222-3333-4444-555555555555"
	_, err = h2.Create(ctx, request)
	require.Error(t, err, "a DELETE's resend reads the VPC like any create")
}

// Test_MainRouteTableAssociation_List checks that a list has a resource for each route table with a marker.
func Test_MainRouteTableAssociation_List(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	other := native.CreateRequest{Region: testRegion, Properties: map[string]any{"VpcId": mainTestOtherVpc, "RouteTableId": mainTestForeign}, ClientToken: "22222222-2222-3333-4444-555555555555"}
	otherID, err := h.Create(ctx, other)
	require.NoError(t, err)
	_, err = api.CreateTags(ctx, rawTag(mainTestForeign, originalMainTag+"/not-a-marker", "x"), inRegion(testRegion))
	require.NoError(t, err)
	settle(api)
	resources, err := h.List(ctx, testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 2, "a tag without a marker is no resource")
	require.Equal(t, otherID, resources[1].Identifier)
	require.Equal(t, id, resources[0].Identifier)
	require.Equal(t, map[string]any{"VpcId": mainTestVpc, "Marker": mainTestMarker, "RouteTableId": mainTestTable, "OriginalRouteTableId": mainTestOriginal,
		"AssociationId": resources[0].Properties["AssociationId"]}, resources[0].Properties)

	_, err = api.CreateTags(ctx, tagInput(mainTestChanged, mainTestMarker), inRegion(testRegion))
	require.NoError(t, err)
	for range tagLagReads {
		_, _ = h.Read(ctx, testRegion, id)
	}
	resources, err = h.List(ctx, testRegion)
	require.NoError(t, err)
	require.NotContains(t, resources[0].Properties, "OriginalRouteTableId", "two tables have the marker")
}

// hidingTags is the fake with reads that show no tags, or no main association.
type hidingTags struct {
	*mainFake
	mains bool
}

func (h *hidingTags) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	out, err := h.mainFake.DescribeRouteTables(ctx, in, opts...)
	for i := range out.RouteTables {
		if h.mains {
			out.RouteTables[i].Associations = nil
			continue
		}
		out.RouteTables[i].Tags = nil
	}
	return out, err
}

// Test_MainRouteTableAssociation_Unconfirmed checks changes AWS accepts but no read shows, and calls AWS rejects after
// the handler read the VPC.
func Test_MainRouteTableAssociation_Unconfirmed(t *testing.T) {
	ctx := t.Context()
	_, api := newMainHandler()
	h := NewMainRouteTableAssociation(&hidingTags{mainFake: api})
	h.wait = noPause
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, mainTestID, id)
	require.Equal(t, native.OutcomeUnknown, requireMainFailureOutcome(t, err), "AWS tagged the original, but no read shows it")
	require.Zero(t, api.calls["ReplaceRouteTableAssociation"], "the handler never replaces before a read shows the tag")

	_, err = h.Create(ctx, createRequest(map[string]any{"VpcId": mainTestVpc}))
	require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), "set RouteTableId")

	h, api = newMainHandler()
	id, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	properties, err := h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	rejected := &native.Failure{Message: "denied", ClientError: true, Outcome: native.OutcomeRejected}
	api.errs["ReplaceRouteTableAssociation"] = rejected
	require.Equal(t, rejected, h.Update(ctx, updateRequest(t, id, properties, mainProps(mainTestChanged))))
	require.Equal(t, rejected, h.Delete(ctx, testRegion, id))
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal))

	// A list whose read of the main route tables leaves out a VPC lists nothing for it.
	resources, err := NewMainRouteTableAssociation(&hidingTags{mainFake: api, mains: true}).List(ctx, testRegion)
	require.NoError(t, err)
	require.Empty(t, resources)
}

// failingReads is the fake with reads that fail once the first ok reads are done.
type failingReads struct {
	*mainFake
	ok int
}

func (f *failingReads) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	if f.ok <= 0 {
		return nil, errors.New("connection reset")
	}
	f.ok--
	return f.mainFake.DescribeRouteTables(ctx, in, opts...)
}

// Test_MainRouteTableAssociation_ReadFails checks reads that fail during a change: before it, the change is rejected,
// and after the tag, AWS may have the tag, so the create keeps the identifier.
func Test_MainRouteTableAssociation_ReadFails(t *testing.T) {
	ctx := t.Context()
	_, api := newMainHandler()
	h := NewMainRouteTableAssociation(&failingReads{mainFake: api})
	h.wait = noPause
	err := h.Update(ctx, updateRequest(t, mainTestID, mainProps(mainTestOriginal), mainProps(mainTestTable)))
	require.Equal(t, native.OutcomeRejected, requireMainFailureOutcome(t, err))

	// The create's reads: its own key five times, the VPC, the tag until it shows, and the VPC again, which fails.
	_, api = newMainHandler()
	h = NewMainRouteTableAssociation(&failingReads{mainFake: api, ok: mainLookReads + 1 + tagLagReads + 1})
	h.wait = noPause
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, mainTestID, id)
	require.ErrorContains(t, err, "connection reset")
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal))
}

// stopsAfterTag is the fake for a create that stops once a read shows its tag, before its check for other resources'
// keys: the read after that fails. before runs before the create's tag call.
type stopsAfterTag struct {
	*mainFake
	marker string
	before func()
	tagged bool
	shown  bool
}

func (s *stopsAfterTag) CreateTags(ctx context.Context, in *awsec2.CreateTagsInput, opts ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error) {
	if s.before != nil {
		s.before()
	}
	s.tagged = true
	return s.mainFake.CreateTags(ctx, in, opts...)
}

func (s *stopsAfterTag) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	if s.shown {
		return nil, errors.New("UCP stopped")
	}
	out, err := s.mainFake.DescribeRouteTables(ctx, in, opts...)
	if err == nil && s.tagged {
		for _, t := range out.RouteTables {
			s.shown = s.shown || slices.ContainsFunc(t.Tags, func(tag types.Tag) bool { return aws.ToString(tag.Key) == markerKey(s.marker) })
		}
	}
	return out, err
}

// Test_MainRouteTableAssociation_ResendAfterOther checks a create that stopped between its tag and its check for
// other resources' keys, while another alias's create got past its checks, and is sent again: the resend gets 409
// instead of returning the identifier, so UCP never changes the main route table over the other alias's. When the
// other alias only tagged, the resend removes its own tag. When the other alias also made its route table main, the
// resend keeps its tag, because it can't tell who changed the main route table.
func Test_MainRouteTableAssociation_ResendAfterOther(t *testing.T) {
	ctx := t.Context()
	other := native.CreateRequest{Region: testRegion, Properties: mainProps(mainTestChanged), ClientToken: "22222222-2222-3333-4444-555555555555"}
	otherMarker := native.GenerateName(other.ClientToken)
	for name, finished := range map[string]bool{"the other alias only tagged": false, "the other alias changed the main route table": true} {
		t.Run(name, func(t *testing.T) {
			_, api := newMainHandler()
			first := &stopsAfterTag{mainFake: api, marker: mainTestMarker}
			// The other alias's create runs before this one tags: it sees no other key, tags, checks again, and then
			// changes the main route table, or stops once its tag shows.
			first.before = func() {
				var second MainRouteTableAPI = api
				if !finished {
					second = &stopsAfterTag{mainFake: api, marker: otherMarker}
				}
				h := NewMainRouteTableAssociation(second)
				h.wait = noPause
				_, err := h.Create(ctx, other)
				require.Equal(t, finished, err == nil, err)
			}
			h := NewMainRouteTableAssociation(first)
			h.wait = noPause
			id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
			require.Equal(t, mainTestID, id)
			require.ErrorContains(t, err, "UCP stopped")
			settle(api)
			require.Equal(t, mainTestMarker+","+otherMarker, markerOf(api, mainTestOriginal), "both tagged the original")

			h = NewMainRouteTableAssociation(api)
			h.wait = noPause
			id, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.Conflict)
			require.Contains(t, failure.Message, mainTestOriginal)
			settle(api)
			if finished {
				require.Equal(t, mainTestID, id, "the tag stays to restore the original")
				require.Equal(t, native.OutcomePartial, failure.Outcome)
				require.Equal(t, mainTestChanged, mainOf(api, mainTestVpc), "the other alias's change stays")
				require.Equal(t, mainTestMarker+","+otherMarker, markerOf(api, mainTestOriginal))
				return
			}
			require.Empty(t, id)
			require.Equal(t, native.OutcomeRejected, failure.Outcome)
			require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
			require.Equal(t, otherMarker, markerOf(api, mainTestOriginal), "the resend removed only its own tag")
		})
	}

	// A resend that a DELETE sends returns the identifier, so the delete restores the original and removes the tag.
	_, api := newMainHandler()
	_, err := api.CreateTags(ctx, tagInput(mainTestOriginal, mainTestMarker), inRegion(testRegion))
	require.NoError(t, err)
	_, err = api.CreateTags(ctx, tagInput(mainTestOriginal, otherMarker), inRegion(testRegion))
	require.NoError(t, err)
	settle(api)
	h := NewMainRouteTableAssociation(api)
	h.wait = noPause
	request := createRequest(mainProps(mainTestTable))
	request.FromRecord = true
	id, err := h.Create(ctx, request)
	require.NoError(t, err)
	require.Equal(t, mainTestID, id)

	api.errs["DescribeRouteTables"] = fault("RequestLimitExceeded")
	_, err = (&MainRouteTableAssociation{api: &regionFound{mainFake: api}, wait: noPause}).Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, native.OutcomeRejected, requireMainFailureOutcome(t, err), "a read before any change changed nothing")

	// The VPC of the tag reads as gone, such as a VPC deleted since: the resend returns its identifier, which reads as
	// gone too.
	delete(api.errs, "DescribeRouteTables")
	api.store.Remove(vpcMainStoreType, mainTestVpc)
	id, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	require.Equal(t, mainTestID, id)
}

// regionFound is the fake whose reads of the whole region by a tag key succeed, while every other read fails as errs
// says.
type regionFound struct {
	*mainFake
}

func (r *regionFound) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	if slices.ContainsFunc(in.Filters, func(f types.Filter) bool { return aws.ToString(f.Name) == "tag-key" }) {
		saved := r.errs["DescribeRouteTables"]
		delete(r.errs, "DescribeRouteTables")
		defer func() { r.errs["DescribeRouteTables"] = saved }()
	}
	return r.mainFake.DescribeRouteTables(ctx, in, opts...)
}

// regionLagging is the fake whose reads of the whole region by a tag key find nothing, as reads that lag the tag do.
type regionLagging struct {
	*mainFake
}

func (r *regionLagging) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	if slices.ContainsFunc(in.Filters, func(f types.Filter) bool { return aws.ToString(f.Name) == "tag-key" }) {
		return &awsec2.DescribeRouteTablesOutput{}, nil
	}
	return r.mainFake.DescribeRouteTables(ctx, in, opts...)
}

// Test_MainRouteTableAssociation_ResendFoundInVpc checks a create sent again whose reads of the whole region miss the
// tag of its first attempt, while the read of the VPC shows it: it continues from that tag, and tags nothing else.
func Test_MainRouteTableAssociation_ResendFoundInVpc(t *testing.T) {
	ctx := t.Context()
	h, api := newMainHandler()
	api.failer.FailOn(1, errors.New("connection reset"), true)
	_, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Error(t, err)
	settle(api)

	h = NewMainRouteTableAssociation(&regionLagging{mainFake: api})
	h.wait = noPause
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	require.Equal(t, mainTestID, id)
	require.Equal(t, 1, api.calls["CreateTags"])
	require.Equal(t, 1, api.calls["ReplaceRouteTableAssociation"])
	require.Empty(t, markerOf(api, mainTestTable), "the main route table isn't taken as the original")
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal))
}

// otherMainToken is the client token of another alias's create for mainTestVpc, and otherMainMarker its marker.
const otherMainToken = "22222222-2222-3333-4444-555555555555"

var otherMainMarker = native.GenerateName(otherMainToken)

// associationOf returns the main association of the VPC, as the fake has it now.
func associationOf(api *mainFake, vpc string) string {
	return api.store.Resource(vpcMainStoreType, vpc)["AssociationId"].(string)
}

// Test_MainRouteTableAssociation_RetryAfterFailedCreate checks a deploy and a delete after a create that tagged the
// original, then failed before it changed the main route table, and saved its identifier because removing its tag
// failed. With another alias's tag on the original, the deploy gets 409 and changes nothing, and the delete removes
// only the create's tag. Without one, the deploy makes the template's route table main, and the delete then restores
// the original.
func Test_MainRouteTableAssociation_RetryAfterFailedCreate(t *testing.T) {
	ctx := t.Context()
	rejected := &native.Failure{Message: "InvalidParameterValue", ClientError: true, Outcome: native.OutcomeRejected}
	for name, competing := range map[string]bool{"another alias tagged the original": true, "no other alias": false} {
		t.Run(name, func(t *testing.T) {
			_, api := newMainHandler()
			// Another alias's create tags the original right after this one, and this one's reads then show it, or
			// AWS rejects this one's replace. Removing this one's tag fails either way.
			fake := &interleaved{mainFake: api, run: func() {
				api.errs["DeleteTags"] = errors.New("connection reset")
				if !competing {
					api.errs["ReplaceRouteTableAssociation"] = rejected
					return
				}
				_, err := api.CreateTags(ctx, tagInput(mainTestOriginal, otherMainMarker), inRegion(testRegion))
				require.NoError(t, err)
			}}
			h := NewMainRouteTableAssociation(fake)
			h.wait = noPause
			id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
			require.Equal(t, mainTestID, id, "UCP saves the identifier, because the tag may still be there")
			require.Equal(t, native.OutcomePartial, requireMainFailureOutcome(t, err))
			clear(api.errs)
			settle(api)
			require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
			association := associationOf(api, mainTestVpc)
			replaces := api.calls["ReplaceRouteTableAssociation"]

			h = NewMainRouteTableAssociation(api)
			h.wait = noPause
			properties, err := h.Read(ctx, testRegion, id)
			require.NoError(t, err)
			err = h.Update(ctx, updateRequest(t, id, properties, mainProps(mainTestTable)))
			if !competing {
				require.NoError(t, err, "nothing else manages the main route table")
				require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))
				require.NoError(t, h.Delete(ctx, testRegion, id))
				require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
				require.Empty(t, markerOf(api, mainTestOriginal))
				return
			}
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.Conflict)
			require.Equal(t, native.OutcomeRejected, failure.Outcome)
			require.Contains(t, failure.Message, "deploy again")
			require.Equal(t, replaces, api.calls["ReplaceRouteTableAssociation"], "the deploy changes nothing")

			require.NoError(t, h.Delete(ctx, testRegion, id))
			require.Equal(t, otherMainMarker, markerOf(api, mainTestOriginal), "the delete removes only its own tag")
			require.Equal(t, association, associationOf(api, mainTestVpc), "the delete leaves the main association as it is")
		})
	}
}

// Test_MainRouteTableAssociation_DeleteNeverChanged checks deletes of resources that never made a route table main,
// while something else did: another alias's create, after this one stopped between its tag and its check for other
// aliases' keys, or a person, after this one stopped. Each delete removes only its own tag and leaves the main route
// table as it is, rather than restoring the original over the other change.
func Test_MainRouteTableAssociation_DeleteNeverChanged(t *testing.T) {
	ctx := t.Context()
	other := native.CreateRequest{Region: testRegion, Properties: mainProps(mainTestChanged), ClientToken: otherMainToken}
	for name, alias := range map[string]bool{"another alias": true, "a person": false} {
		t.Run(name, func(t *testing.T) {
			_, api := newMainHandler()
			first := &stopsAfterTag{mainFake: api, marker: mainTestMarker}
			if alias {
				first.before = func() {
					h := NewMainRouteTableAssociation(api)
					h.wait = noPause
					_, err := h.Create(ctx, other)
					require.NoError(t, err)
				}
			}
			h := NewMainRouteTableAssociation(first)
			h.wait = noPause
			id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
			require.Equal(t, mainTestID, id)
			require.ErrorContains(t, err, "UCP stopped")
			if !alias {
				_, err := api.ReplaceRouteTableAssociation(ctx, &awsec2.ReplaceRouteTableAssociationInput{AssociationId: aws.String(associationOf(api, mainTestVpc)), RouteTableId: aws.String(mainTestChanged)}, inRegion(testRegion))
				require.NoError(t, err)
			}
			settle(api)
			association := associationOf(api, mainTestVpc)

			h = NewMainRouteTableAssociation(api)
			h.wait = noPause
			require.NoError(t, h.Delete(ctx, testRegion, id))
			require.Equal(t, mainTestChanged, mainOf(api, mainTestVpc), "the other change stays")
			require.Equal(t, association, associationOf(api, mainTestVpc))
			require.NotContains(t, markerOf(api, mainTestOriginal), mainTestMarker)
			if !alias {
				return
			}
			require.Equal(t, otherMainMarker, markerOf(api, mainTestOriginal))
			settle(api)
			require.NoError(t, h.Delete(ctx, testRegion, mainTestVpc+"|"+otherMainMarker), "the other alias restores the original")
			require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
			require.Empty(t, markerOf(api, mainTestOriginal))
		})
	}
}

// Test_MainRouteTableAssociation_CompetingMarker checks that another key that starts with originalMainTag, put on a
// route table after the resource made its route table main, such as by another alias's create that failed after its
// tag, blocks an update and a delete, which change nothing, until it is gone.
func Test_MainRouteTableAssociation_CompetingMarker(t *testing.T) {
	h, api := newMainHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.NoError(t, err)
	properties, err := h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	_, err = api.CreateTags(ctx, tagInput(mainTestChanged, otherMainMarker), inRegion(testRegion))
	require.NoError(t, err)
	settle(api)
	replaces := api.calls["ReplaceRouteTableAssociation"]

	for again, err := range map[string]error{
		"deploy": h.Update(ctx, updateRequest(t, id, properties, mainProps(mainTestChanged))),
		"delete": h.Delete(ctx, testRegion, id),
	} {
		var failure *native.Failure
		require.ErrorAs(t, err, &failure, again)
		require.True(t, failure.Conflict, again)
		require.Equal(t, native.OutcomeRejected, failure.Outcome, again)
		require.Contains(t, failure.Message, mainTestChanged, again)
		require.Contains(t, failure.Message, "then "+again+" again", again)
	}
	require.Equal(t, replaces, api.calls["ReplaceRouteTableAssociation"])
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))
	require.Equal(t, mainTestMarker, markerOf(api, mainTestOriginal))

	_, err = api.DeleteTags(ctx, &awsec2.DeleteTagsInput{Resources: []string{mainTestChanged}, Tags: []types.Tag{{Key: aws.String(markerKey(otherMainMarker))}}}, inRegion(testRegion))
	require.NoError(t, err)
	settle(api)
	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Equal(t, mainTestOriginal, mainOf(api, mainTestVpc))
	require.Empty(t, markerOf(api, mainTestOriginal))
}

// failingRecord is the fake whose CreateTags fails for a tag whose value records an association.
type failingRecord struct {
	*mainFake
}

func (f *failingRecord) CreateTags(ctx context.Context, in *awsec2.CreateTagsInput, opts ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error) {
	if strings.HasPrefix(aws.ToString(in.Tags[0].Value), "rtbassoc-") {
		return nil, &native.Failure{Message: "denied", ClientError: true, Outcome: native.OutcomeRejected}
	}
	return f.mainFake.CreateTags(ctx, in, opts...)
}

// Test_MainRouteTableAssociation_RecordFails checks a create whose replace took effect, but whose record of the
// association it set failed, or whose reads fail after it: the create keeps the identifier and fails, partial or
// unknown. Without the record, a delete can't tell that the resource set the main route table, so it removes only the
// tag.
func Test_MainRouteTableAssociation_RecordFails(t *testing.T) {
	ctx := t.Context()
	_, api := newMainHandler()
	h := NewMainRouteTableAssociation(&failingRecord{mainFake: api})
	h.wait = noPause
	id, err := h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, mainTestID, id)
	require.Equal(t, native.OutcomePartial, requireMainFailureOutcome(t, err), "AWS made the route table main")
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))
	settle(api)
	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))
	require.Empty(t, markerOf(api, mainTestOriginal))

	// The reads: its own key five times, the VPC, the tag until it shows, the VPC again, then the record's reads fail.
	_, api = newMainHandler()
	h = NewMainRouteTableAssociation(&failingReads{mainFake: api, ok: mainLookReads + 1 + tagLagReads + 2})
	h.wait = noPause
	id, err = h.Create(ctx, createRequest(mainProps(mainTestTable)))
	require.Equal(t, mainTestID, id)
	require.Contains(t, requireMainFailure(t, err, native.OutcomeUnknown, false), "connection reset")
	require.Equal(t, mainTestTable, mainOf(api, mainTestVpc))
}
