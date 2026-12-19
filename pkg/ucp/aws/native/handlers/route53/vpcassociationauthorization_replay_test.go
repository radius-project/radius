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

package route53

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a private hosted zone of the recording account, RADIUS_REC_HOSTED_ZONE, and a VPC of another
// account, RADIUS_REC_OTHER_VPC in RADIUS_REC_OTHER_VPC_REGION, whose ID is RADIUS_REC_OTHER_ACCOUNT. The handler
// never calls the other account.
const (
	zoneInput         = "RADIUS_REC_HOSTED_ZONE"
	otherVPCInput     = "RADIUS_REC_OTHER_VPC"
	otherRegionInput  = "RADIUS_REC_OTHER_VPC_REGION"
	otherAccountInput = "RADIUS_REC_OTHER_ACCOUNT"
)

// replay returns the session for the cassette file, a handler that uses its AWS config, and the properties of the
// authorization of the other account's VPC for the zone.
func replay(t *testing.T, file string) (*awsreplay.Session, *VPCAssociationAuthorization, map[string]any) {
	s := awsreplay.New(t, file)
	s.ScrubAccount(s.Input(otherAccountInput))
	h := NewVPCAssociationAuthorization(route53.NewFromConfig(s.Config(t.Context())))
	h.wait = func(_ context.Context, d time.Duration) { s.Wait(d) }
	return s, h, props(s.Input(zoneInput), s.Input(otherRegionInput), s.Input(otherVPCInput))
}

// Test_Replay_VPCAssociationAuthorization authorizes another account's VPC for a private hosted zone and deletes the
// authorization, against AWS's responses, from a request in us-west-2. Route 53 answers a create sent again for the
// authorization with success, so the SDK's retries of a create are safe.
func Test_Replay_VPCAssociationAuthorization(t *testing.T) {
	s, h, properties := replay(t, "testdata/vpcassociationauthorization.json")
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: properties,
		Poll:       time.Second,
		Between: func() {
			defer s.Scope(authorizationType, "create")()
			id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: properties})
			require.NoError(t, err, "Route 53 answers a create of an authorization the zone has with success")
			want, _ := h.Identifier(properties)
			require.Equal(t, want, id)
		},
	}.Run(t)
}

// Test_Replay_VPCAssociationAuthorizationErrors checks how the handler reports Route 53's answers, recorded from real
// calls: a read and a delete of an authorization the zone doesn't have, and of a zone Route 53 doesn't have, find
// nothing, and a create for a zone Route 53 doesn't have is a request AWS rejected and applied none of.
func Test_Replay_VPCAssociationAuthorizationErrors(t *testing.T) {
	s, h, properties := replay(t, "testdata/vpcassociationauthorizationerrors.json")
	ctx := t.Context()
	region := awsreplay.Region
	zone, vpc := properties["HostedZoneId"].(string), properties["VPC"].(map[string]any)["VPCId"].(string)
	unauthorized := zone + "|eu-west-1|" + vpc
	missing := missingZone + "|" + region + "|" + vpc

	// in runs call with only the permissions the schema lists for op, when recording.
	in := func(op string, call func()) {
		defer s.Scope(authorizationType, op)()
		call()
	}

	in("read", func() {
		_, err := h.Read(ctx, region, unauthorized)
		require.ErrorIs(t, err, native.ErrNotFound, "the zone doesn't authorize the VPC in that Region")
		_, err = h.Read(ctx, region, missing)
		require.ErrorIs(t, err, native.ErrNotFound, "a zone Route 53 doesn't have")
	})
	in("delete", func() {
		require.ErrorIs(t, h.Delete(ctx, region, unauthorized), native.ErrNotFound, "Route 53 answers VPCAssociationAuthorizationNotFound")
		require.ErrorIs(t, h.Delete(ctx, region, missing), native.ErrNotFound, "Route 53 answers NoSuchHostedZone")
	})
	in("create", func() {
		id, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: props(missingZone, region, vpc)})
		require.Empty(t, id)
		require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), noSuchZone)
	})
}
