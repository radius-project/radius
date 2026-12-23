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
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
)

const (
	// zoneStoreType keeps the fake's hosted zones in the store, apart from the authorizations the handler serves.
	zoneStoreType = "AWS::Route53::HostedZone"

	// testZone and otherZone are private hosted zones the fake has, and publicZone a public one. missingZone is one
	// it doesn't have.
	testZone    = "Z1PA6795UKMFR9"
	otherZone   = "Z2OTHERZONE0001"
	publicZone  = "Z3PUBLICZONE001"
	missingZone = "Z0000000000000000000A"

	// testVPC and otherVPC are VPCs of another account, and testRegion the Region of both.
	testVPC    = "vpc-0123456789abcdef0"
	otherVPC   = "vpc-0fedcba9876543210"
	testRegion = "us-west-2"

	// staleReads is how many lists of a zone's authorizations after a change still return the earlier ones.
	staleReads = 2

	// defaultPage is how many VPCs a list returns when the call doesn't say.
	defaultPage = 50

	// invalidInput is the code of a value Route 53 doesn't take, invalidVPCID of a VPC ID it doesn't take, and
	// invalidToken of a NextToken it didn't give.
	invalidInput = "InvalidInput"
	invalidVPCID = "InvalidVPCId"
	invalidToken = "InvalidPaginationToken"

	// maxZoneID is the longest hosted zone ID the API takes.
	maxZoneID = 32

	// zoneQuota is how many authorizations a zone can have, from the quotas page, and tooMany the code of a create past
	// it.
	zoneQuota = 1000
	tooMany   = "TooManyVPCAssociationAuthorizations"
)

// fakeVPCID is the form of a VPC ID Route 53 takes, as live calls showed: vpc-12345678 and vpc-123456789 were taken,
// and vpc-1234567, VPC-12345678, and vpc-0123456789ABCDEF0 got InvalidVPCId.
var fakeVPCID = regexp.MustCompile(`^vpc-[0-9a-f]{8,}$`)

// addZones adds the fake's hosted zones to store. Route 53 authorizes a VPC for a public zone as for a private one, so
// the fake keeps no kind.
func addZones(store *awsfake.CloudControl) {
	for _, zone := range []string{testZone, otherZone, publicZone} {
		store.Put(zoneStoreType, zone, map[string]any{"Id": zone})
	}
}

// fake is an in-memory Route 53 API for VPC association authorizations. It keeps them in an awsfake store, in the
// type's property format, so the suite's Cloud Control sees the same resources, and the hosted zones under
// zoneStoreType. It follows the rules in authorizationAPI, and where AWS's docs are silent it takes the side that is
// harder for the handler: a list of a zone's authorizations returns the earlier ones for staleReads lists after a
// change, and a zone it holds answers every change with the busy code until it is released.
type fake struct {
	store *awsfake.CloudControl

	mu    sync.Mutex
	calls []string
	stale map[string]*staleList

	// busy maps a zone to the code a change to its authorizations gets while another change is in progress.
	busy map[string]string

	// errs maps a method name to an error the call returns instead of acting.
	errs map[string]error

	// tokens maps each NextToken a list returned to the zone it lists and the offset of the next page, and issued
	// counts them, so every token is new.
	tokens map[string]pageToken
	issued int
}

// pageToken is where the next page of a list of a zone starts.
type pageToken struct {
	zone  string
	start int
}

// staleList is what lists of a zone return for a while after a change: before, for reads more lists, while AWS has
// after.
type staleList struct {
	before []string
	after  []string
	reads  int
}

var _ API = (*fake)(nil)

func newFake(store *awsfake.CloudControl) *fake {
	return &fake{store: store, stale: map[string]*staleList{}, busy: map[string]string{}, errs: map[string]error{}, tokens: map[string]pageToken{}}
}

// apiError returns Route 53's error with code, which it answers with status.
func apiError(operation string, code string, status int, message string) error {
	return &smithy.OperationError{
		ServiceID:     "Route 53",
		OperationName: operation,
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// begin records the call, and fails it when the handler didn't set the region.
func (f *fake) begin(name string, opts []func(*route53.Options)) error {
	f.calls = append(f.calls, name)
	o := route53.Options{}
	for _, opt := range opts {
		opt(&o)
	}
	if o.Region == "" {
		return errors.New(name + " was called without a region")
	}
	return f.errs[name]
}

// hold makes the zone busy, so a change gets code until the returned function releases it.
func (f *fake) hold(zone string, code string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.busy[zone] = code
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.busy, zone)
	}
}

// zone returns the ID of the zone the call names, without the /hostedzone/ prefix the SDK strips, or Route 53's error
// for one it doesn't take or doesn't have. It answers an ID in lowercase as one it doesn't have, as live calls showed.
func (f *fake) zone(operation string, id *string) (string, error) {
	zone := strings.TrimPrefix(strings.TrimPrefix(aws.ToString(id), "/"), "hostedzone/")
	switch {
	case zone == "":
		return "", apiError(operation, invalidInput, http.StatusBadRequest, "1 validation error detected: Value null at 'hostedZoneId' failed to satisfy constraint: Member must not be null")
	case len(zone) > maxZoneID:
		return "", apiError(operation, invalidInput, http.StatusBadRequest, "1 validation error detected: Value '"+zone+"' at 'hostedZoneId' failed to satisfy constraint: Member must have length less than or equal to 32")
	case strings.ToUpper(zone) != zone:
		return "", apiError(operation, noSuchZone, http.StatusNotFound, "You must enter the resource ID in uppercase.")
	case f.store.Resource(zoneStoreType, zone) == nil:
		return "", apiError(operation, noSuchZone, http.StatusNotFound, "No hosted zone found with ID: "+zone)
	}
	return zone, nil
}

// vpc checks the VPC of a create or a delete, and returns its key in the zone. It takes every VPCRegion of the SDK's
// enum, as live calls took Regions of other partitions, such as cn-north-1 and us-gov-west-1.
func vpc(operation string, v *types.VPC) (string, error) {
	switch {
	case v == nil || aws.ToString(v.VPCId) == "" || v.VPCRegion == "":
		return "", apiError(operation, invalidInput, http.StatusBadRequest, "Invalid XML ; VPC must have VPCId and VPCRegion")
	case !slices.Contains(v.VPCRegion.Values(), v.VPCRegion):
		return "", apiError(operation, invalidInput, http.StatusBadRequest, "1 validation error detected: Value '"+string(v.VPCRegion)+"' at 'vPC.vPCRegion' failed to satisfy constraint: Member must satisfy enum value set")
	case len(aws.ToString(v.VPCId)) > maxVPCID:
		return "", apiError(operation, invalidInput, http.StatusBadRequest, "1 validation error detected: Value at 'vPC.vPCId' failed to satisfy constraint: Member must have length less than or equal to 1024")
	case !fakeVPCID.MatchString(aws.ToString(v.VPCId)):
		return "", apiError(operation, invalidVPCID, http.StatusBadRequest, "Invalid vpc id: "+aws.ToString(v.VPCId))
	}
	return string(v.VPCRegion) + "|" + aws.ToString(v.VPCId), nil
}

// authorized returns the keys of the zone's authorizations, VPCRegion|VPCId, sorted, as AWS has them.
func (f *fake) authorized(zone string) []string {
	out := []string{}
	for _, id := range f.store.List(authorizationType) {
		if z, key, _ := strings.Cut(id, "|"); z == zone {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// listedNow returns the keys of the zone's authorizations as a list sees them, the earlier ones for staleReads lists
// after a change.
func (f *fake) listedNow(zone string) []string {
	now := f.authorized(zone)
	if s := f.stale[zone]; s != nil {
		if s.reads > 0 && slices.Equal(now, s.after) {
			s.reads--
			return s.before
		}
		delete(f.stale, zone)
	}
	return now
}

// change applies change to the zone's authorizations, and makes lists return the earlier ones for staleReads lists.
func (f *fake) change(zone string, change func()) {
	before := f.authorized(zone)
	change()
	f.stale[zone] = &staleList{before: before, after: f.authorized(zone), reads: staleReads}
}

// changing returns the busy error for a change to the zone, or nil.
func (f *fake) changing(operation string, zone string) error {
	switch code := f.busy[zone]; code {
	case "":
		return nil
	case priorRequestNotComplete:
		return apiError(operation, code, http.StatusBadRequest, "The request was rejected because Route 53 was still processing a prior request.")
	default:
		return apiError(operation, code, http.StatusBadRequest, "A conflicting modification to the authorizations in place for "+zone+" occurred. Please retry.")
	}
}

func (f *fake) CreateVPCAssociationAuthorization(ctx context.Context, in *route53.CreateVPCAssociationAuthorizationInput, opts ...func(*route53.Options)) (*route53.CreateVPCAssociationAuthorizationOutput, error) {
	const operation = "CreateVPCAssociationAuthorization"
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin(operation, opts); err != nil {
		return nil, err
	}
	key, err := vpc(operation, in.VPC)
	if err != nil {
		return nil, err
	}
	zone, err := f.zone(operation, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	if err := f.changing(operation, zone); err != nil {
		return nil, err
	}
	// Route 53 answers a create of an authorization the zone has with success, and authorizes a VPC for a public zone
	// too, as live calls showed.
	if f.store.Resource(authorizationType, zone+"|"+key) == nil {
		if len(f.authorized(zone)) >= zoneQuota {
			return nil, apiError(operation, tooMany, http.StatusBadRequest, "You've created the maximum number of authorizations that can be created for the specified hosted zone.")
		}
		f.change(zone, func() {
			f.store.Put(authorizationType, zone+"|"+key, map[string]any{
				"HostedZoneId": zone,
				"VPC":          map[string]any{"VPCId": aws.ToString(in.VPC.VPCId), "VPCRegion": string(in.VPC.VPCRegion)},
			})
		})
	}
	return &route53.CreateVPCAssociationAuthorizationOutput{HostedZoneId: aws.String(zone), VPC: in.VPC}, nil
}

func (f *fake) DeleteVPCAssociationAuthorization(ctx context.Context, in *route53.DeleteVPCAssociationAuthorizationInput, opts ...func(*route53.Options)) (*route53.DeleteVPCAssociationAuthorizationOutput, error) {
	const operation = "DeleteVPCAssociationAuthorization"
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin(operation, opts); err != nil {
		return nil, err
	}
	key, err := vpc(operation, in.VPC)
	if err != nil {
		return nil, err
	}
	zone, err := f.zone(operation, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	if err := f.changing(operation, zone); err != nil {
		return nil, err
	}
	if f.store.Resource(authorizationType, zone+"|"+key) == nil {
		return nil, apiError(operation, authorizationNotFound, http.StatusNotFound, "No authorization exists for hosted zone: "+zone+" and vpc: "+aws.ToString(in.VPC.VPCId)+", "+string(in.VPC.VPCRegion))
	}
	f.change(zone, func() { f.store.Remove(authorizationType, zone+"|"+key) })
	return &route53.DeleteVPCAssociationAuthorizationOutput{}, nil
}

func (f *fake) ListVPCAssociationAuthorizations(ctx context.Context, in *route53.ListVPCAssociationAuthorizationsInput, opts ...func(*route53.Options)) (*route53.ListVPCAssociationAuthorizationsOutput, error) {
	const operation = "ListVPCAssociationAuthorizations"
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin(operation, opts); err != nil {
		return nil, err
	}
	zone, err := f.zone(operation, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	limit := defaultPage
	if in.MaxResults != nil {
		if *in.MaxResults <= 0 {
			return nil, apiError(operation, invalidInput, http.StatusBadRequest, "maxresults must be a positive integer.")
		}
		limit = int(*in.MaxResults)
	}
	start := 0
	if in.NextToken != nil {
		// Route 53's tokens are opaque, so the fake takes only one it returned for a list of the zone.
		token, ok := f.tokens[*in.NextToken]
		if !ok || token.zone != zone {
			return nil, apiError(operation, invalidToken, http.StatusBadRequest, "The value that you specified to get the next page of results is invalid.")
		}
		start = token.start
	}
	keys := f.listedNow(zone)
	// Route 53 returns an empty list, not none, for a zone with no authorizations, as live calls showed.
	out := &route53.ListVPCAssociationAuthorizationsOutput{HostedZoneId: aws.String(zone), VPCs: []types.VPC{}}
	for i := start; i < len(keys) && i < start+limit; i++ {
		region, id, _ := strings.Cut(keys[i], "|")
		out.VPCs = append(out.VPCs, types.VPC{VPCId: aws.String(id), VPCRegion: types.VPCRegion(region)})
	}
	if start+limit < len(keys) {
		f.issued++
		next := "token-" + strconv.Itoa(f.issued)
		f.tokens[next] = pageToken{zone: zone, start: start + limit}
		out.NextToken = aws.String(next)
	}
	return out, nil
}
