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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a VPC, RADIUS_REC_MAIN_VPC, its main route table, RADIUS_REC_MAIN_ORIGINAL, and other route
// tables of it: RADIUS_REC_MAIN_TABLE and RADIUS_REC_MAIN_CHANGED, and RADIUS_REC_MAIN_DISPOSABLE, which the rejected
// recording deletes.

// mainRecordingToken is the client token of the recorded creates. The marker the handler tags the original with is
// made from it, so a replay sends the token the recording did.
const mainRecordingToken = "radius-rec-13670c-main-route-table"

// recordedMain is the handler of the recordings, which creates with mainRecordingToken.
type recordedMain struct {
	*MainRouteTableAssociation
}

func (r recordedMain) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	request.ClientToken = mainRecordingToken
	return r.MainRouteTableAssociation.Create(ctx, request)
}

// newRecordedMain returns the handler, which waits between reads only when recording, and its EC2 client.
func newRecordedMain(t *testing.T, s *awsreplay.Session) (*MainRouteTableAssociation, *awsec2.Client) {
	client := awsec2.NewFromConfig(s.Config(t.Context()))
	h := NewMainRouteTableAssociation(client)
	if !s.Recording() {
		h.wait = noPause
	}
	return h, client
}

// requireRestored reads the VPC with the read permissions, and requires its main route table to be the original, with
// no route table tagged.
func requireRestored(t *testing.T, s *awsreplay.Session, h *MainRouteTableAssociation, vpc string, original string) {
	end := s.Scope(mainRouteTableAssociationType, "read")
	r, err := h.routing(t.Context(), awsreplay.Region, vpc)
	end()
	require.NoError(t, err)
	require.Equal(t, original, r.main)
	require.Empty(t, r.keys)
}

// Test_Replay_MainRouteTableAssociation makes a route table the VPC's main route table, changes it to another one,
// and deletes the resource, which makes the original main route table main again, against AWS's responses.
func Test_Replay_MainRouteTableAssociation(t *testing.T) {
	s := awsreplay.New(t, "testdata/mainroutetableassociation.json")
	h, _ := newRecordedMain(t, s)
	vpc, original := s.Input("RADIUS_REC_MAIN_VPC"), s.Input("RADIUS_REC_MAIN_ORIGINAL")
	table, changed := s.Input("RADIUS_REC_MAIN_TABLE"), s.Input("RADIUS_REC_MAIN_CHANGED")
	marker := native.GenerateName(mainRecordingToken)
	nativetest.Lifecycle{
		Handler:     recordedMain{h},
		Session:     s,
		Properties:  map[string]any{"VpcId": vpc, "RouteTableId": table},
		Want:        map[string]any{"VpcId": vpc, "Marker": marker, "RouteTableId": table, "OriginalRouteTableId": original},
		Update:      map[string]any{"VpcId": vpc, "RouteTableId": changed},
		WantUpdated: map[string]any{"VpcId": vpc, "Marker": marker, "RouteTableId": changed, "OriginalRouteTableId": original},
		Poll:        2 * time.Second,
	}.Run(t)
	requireRestored(t, s, h, vpc, original)
}

// deletingAfterTag is the EC2 client of the rejected recording. It makes each of the handler's calls with only the
// permissions of a create, and once the handler tagged the original, it deletes the route table the create makes
// main, with the recording identity's own permissions, so AWS rejects the replace.
type deletingAfterTag struct {
	client *awsec2.Client
	s      *awsreplay.Session
	table  string
}

func (d deletingAfterTag) scope() func() {
	return d.s.Scope(mainRouteTableAssociationType, "create")
}

func (d deletingAfterTag) DescribeRouteTables(ctx context.Context, in *awsec2.DescribeRouteTablesInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeRouteTablesOutput, error) {
	defer d.scope()()
	return d.client.DescribeRouteTables(ctx, in, opts...)
}

func (d deletingAfterTag) ReplaceRouteTableAssociation(ctx context.Context, in *awsec2.ReplaceRouteTableAssociationInput, opts ...func(*awsec2.Options)) (*awsec2.ReplaceRouteTableAssociationOutput, error) {
	defer d.scope()()
	return d.client.ReplaceRouteTableAssociation(ctx, in, opts...)
}

func (d deletingAfterTag) DeleteTags(ctx context.Context, in *awsec2.DeleteTagsInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteTagsOutput, error) {
	defer d.scope()()
	return d.client.DeleteTags(ctx, in, opts...)
}

func (d deletingAfterTag) CreateTags(ctx context.Context, in *awsec2.CreateTagsInput, opts ...func(*awsec2.Options)) (*awsec2.CreateTagsOutput, error) {
	end := d.scope()
	out, err := d.client.CreateTags(ctx, in, opts...)
	end()
	if err == nil {
		_, err = d.client.DeleteRouteTable(ctx, &awsec2.DeleteRouteTableInput{RouteTableId: aws.String(d.table)})
	}
	return out, err
}

// Test_Replay_MainRouteTableAssociationRejected makes a route table AWS doesn't have the VPC's main route table, which
// gets 400 before any change, and a route table someone deletes after the handler tagged the original, which AWS
// answers with InvalidRouteTableID.NotFound. UCP answers 400, and the create removes the tag, so the VPC is as it was.
func Test_Replay_MainRouteTableAssociationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/mainroutetableassociationrejected.json")
	h, client := newRecordedMain(t, s)
	vpc, original, disposable := s.Input("RADIUS_REC_MAIN_VPC"), s.Input("RADIUS_REC_MAIN_ORIGINAL"), s.Input("RADIUS_REC_MAIN_DISPOSABLE")
	request := native.CreateRequest{Region: awsreplay.Region, ClientToken: mainRecordingToken, Properties: map[string]any{"VpcId": vpc, "RouteTableId": "rtb-0880fe37b8cd6f4b7"}}

	end := s.Scope(mainRouteTableAssociationType, "create")
	id, err := h.Create(t.Context(), request)
	end()
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "Set RouteTableId to a route table of the VPC")

	h.api = deletingAfterTag{client: client, s: s, table: disposable}
	request.Properties["RouteTableId"] = disposable
	id, err = h.Create(t.Context(), request)
	require.Empty(t, id, "the create left nothing behind")
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "InvalidRouteTableID.NotFound")
	h.api = client
	requireRestored(t, s, h, vpc, original)
}
