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

// Package route53 has the native handler for Amazon Route 53 VPC association authorizations, which have no
// CloudFormation type.
package route53

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	authorizationType = "AWS::Route53::VPCAssociationAuthorization"

	// noSuchZone is the code of a hosted zone Route 53 doesn't have, and authorizationNotFound of a delete of an
	// authorization the zone doesn't have.
	noSuchZone            = "NoSuchHostedZone"
	authorizationNotFound = "VPCAssociationAuthorizationNotFound"

	// concurrentModification is the code Route 53 answers a change to a zone's authorizations with while another
	// change to them is in progress, and priorRequestNotComplete the code it answers a change to a zone with while an
	// earlier request for the zone is still running. Both change nothing.
	concurrentModification  = "ConcurrentModification"
	priorRequestNotComplete = "PriorRequestNotComplete"

	// listPage is how many VPCs a read asks for in each page.
	listPage = 100

	// authorizationTimeout is how long UCP waits for a create or a delete. Each takes effect at once.
	authorizationTimeout = 5 * time.Minute

	// authorizationReadyTimeout is how long UCP waits for a zone whose authorizations another request is changing.
	// Each change takes effect at once, so the zone is busy only for seconds.
	authorizationReadyTimeout = 10 * time.Minute

	// authorizationCreateVisibility is how long after a create ListVPCAssociationAuthorizations may still not list it
	// (native.Options.CreateVisibility). AWS doesn't document it, and every recorded list showed a change at once, so
	// this is margin; not verified against AWS.
	authorizationCreateVisibility = 15 * time.Second

	// maxVPCID is the longest VPC ID the API takes.
	maxVPCID = 1024

	// confirmReads is how many times a create lists the zone's authorizations before it stops waiting for a list to
	// show it, and confirmPause how long it waits between lists.
	confirmReads = 20
	confirmPause = time.Second
)

var (
	_ native.Handler           = (*VPCAssociationAuthorization)(nil)
	_ native.IdentifierEncoder = (*VPCAssociationAuthorization)(nil)

	inRegion = awsapi.InRegion[route53.Options]

	// zoneID is the form of a hosted zone ID Route 53 takes and returns: uppercase letters and digits, at most 32.
	// The SDK also takes the /hostedzone/ prefix and strips it, but Route 53 never returns it, so a template that sets
	// it is rejected, and an authorization has one identifier.
	zoneID = regexp.MustCompile(`^[A-Z0-9]{1,32}$`)

	// vpcID is the form of a VPC ID Route 53 takes: vpc- and at least 8 lowercase hex digits. It answers any other
	// with InvalidVPCId, as live calls showed.
	vpcID = regexp.MustCompile(`^vpc-[0-9a-f]{8,}$`)
)

// API is the part of the Route 53 client the handler uses.
type API interface {
	CreateVPCAssociationAuthorization(ctx context.Context, params *route53.CreateVPCAssociationAuthorizationInput, optFns ...func(*route53.Options)) (*route53.CreateVPCAssociationAuthorizationOutput, error)
	ListVPCAssociationAuthorizations(ctx context.Context, params *route53.ListVPCAssociationAuthorizationsInput, optFns ...func(*route53.Options)) (*route53.ListVPCAssociationAuthorizationsOutput, error)
	DeleteVPCAssociationAuthorization(ctx context.Context, params *route53.DeleteVPCAssociationAuthorizationInput, optFns ...func(*route53.Options)) (*route53.DeleteVPCAssociationAuthorizationOutput, error)
}

// VPCAssociationAuthorization serves AWS::Route53::VPCAssociationAuthorization: an authorization that lets the
// account that owns a VPC associate it with a private hosted zone of the deploying account. Its identifier is
// HostedZoneId, VPC.VPCRegion, and VPC.VPCId joined with "|", which the template gives. AWS has no call that changes
// an authorization, so every property is create-only. A create sent again for an authorization the zone has succeeds,
// so the SDK's retries are safe.
//
// Route 53 is global: the SDK sends every call to the partition's endpoint, such as route53.amazonaws.com signed for
// us-east-1, whatever Region the request is in. The zone is the busy parent: Route 53 answers a change while another
// change to the zone's authorizations is in progress with ConcurrentModification, and a change to a zone with an
// earlier request still running with PriorRequestNotComplete. Both change nothing, so the handler returns
// native.NotReady and UCP sends the call again.
type VPCAssociationAuthorization struct {
	api  API
	wait awsapi.Pause
}

// NewVPCAssociationAuthorization returns the handler for Route 53 VPC association authorizations.
func NewVPCAssociationAuthorization(api API) *VPCAssociationAuthorization {
	return &VPCAssociationAuthorization{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::Route53::VPCAssociationAuthorization.
func (h *VPCAssociationAuthorization) TypeName() string {
	return authorizationType
}

// Options returns how UCP uses the handler. Route 53 lists authorizations only by hosted zone.
func (h *VPCAssociationAuthorization) Options() native.Options {
	return native.Options{
		List:             native.ListParent,
		Recovery:         native.RecoverByIdentifier,
		CreateTimeout:    authorizationTimeout,
		DeleteTimeout:    authorizationTimeout,
		ReadyTimeout:     authorizationReadyTimeout,
		CreateVisibility: authorizationCreateVisibility,
	}
}

// authorization is the hosted zone and the VPC of an authorization.
type authorization struct {
	zone   string
	region string
	vpc    string
}

// String returns the identifier: the zone, the VPC's Region, and the VPC's ID, joined with "|".
func (a authorization) String() string {
	return a.zone + "|" + a.region + "|" + a.vpc
}

// properties returns the authorization's properties.
func (a authorization) properties() map[string]any {
	return map[string]any{"HostedZoneId": a.zone, "VPC": map[string]any{"VPCId": a.vpc, "VPCRegion": a.region}}
}

// sdkVPC returns the VPC as the SDK's type.
func (a authorization) sdkVPC() *types.VPC {
	return &types.VPC{VPCId: aws.String(a.vpc), VPCRegion: types.VPCRegion(a.region)}
}

// invalid is the failure of a template value the handler can't send. It names the property and what it must be,
// never the value.
func invalid(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, authorizationType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// checks are the rules of the template's values, by path, so UCP rejects one AWS wouldn't take, such as "", before
// any AWS call.
var checks = []struct {
	path  string
	want  string
	valid func(string) bool
}{
	{"HostedZoneId", "the ID of a hosted zone, such as Z1PA6795UKMFR9, without /hostedzone/", zoneID.MatchString},
	{"VPC/VPCId", "the ID of a VPC, such as vpc-0123456789abcdef0", func(s string) bool { return len(s) <= maxVPCID && vpcID.MatchString(s) }},
	// Route 53 takes every value of the SDK's enum, including Regions of other partitions, such as cn-north-1, as live
	// calls showed, and rejects any other with InvalidInput.
	{"VPC/VPCRegion", "the Region of a VPC, such as us-west-2", func(s string) bool { return slices.Contains(types.VPCRegion("").Values(), types.VPCRegion(s)) }},
}

// parse checks the template's values and returns the authorization they give, and whether they give all of it.
func parse(properties map[string]any) (authorization, bool, error) {
	vpc, isMap := properties["VPC"].(map[string]any)
	if properties["VPC"] != nil && !isMap {
		return authorization{}, false, invalid("VPC", "an object with VPCId and VPCRegion")
	}
	values := map[string]any{"HostedZoneId": properties["HostedZoneId"], "VPC/VPCId": vpc["VPCId"], "VPC/VPCRegion": vpc["VPCRegion"]}
	for _, check := range checks {
		value := values[check.path]
		if value == nil {
			continue
		}
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return authorization{}, false, awsapi.Empty(check.path, check.want)
		case !ok || !check.valid(s):
			return authorization{}, false, invalid(check.path, check.want)
		}
	}
	a := authorization{zone: awsapi.String(properties, "HostedZoneId"), region: awsapi.String(vpc, "VPCRegion"), vpc: awsapi.String(vpc, "VPCId")}
	return a, a.zone != "" && a.region != "" && a.vpc != "", nil
}

// Identifier checks the template's values, so UCP rejects one AWS wouldn't take before any AWS call, and returns
// HostedZoneId|VPCRegion|VPCId, or "" when the template leaves any of them out.
func (h *VPCAssociationAuthorization) Identifier(properties map[string]any) (string, error) {
	a, ok, err := parse(properties)
	if !ok || err != nil {
		return "", err
	}
	return a.String(), nil
}

// parseID returns the authorization an identifier names.
func parseID(identifier string) (authorization, error) {
	parts := strings.Split(identifier, "|")
	if len(parts) == 3 {
		a, ok, err := parse(authorization{zone: parts[0], region: parts[1], vpc: parts[2]}.properties())
		if ok && err == nil {
			return a, nil
		}
	}
	return authorization{}, &native.Failure{
		Message:     fmt.Sprintf("the identifier %q of an %s must be HostedZoneId|VPCRegion|VPCId", identifier, authorizationType),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// listed reports whether ListVPCAssociationAuthorizations lists the authorization's VPC for its zone, reading every
// page. It returns ErrNotFound when Route 53 has no such zone.
func (h *VPCAssociationAuthorization) listed(ctx context.Context, region string, a authorization) (bool, error) {
	in := &route53.ListVPCAssociationAuthorizationsInput{HostedZoneId: aws.String(a.zone), MaxResults: aws.Int32(listPage)}
	for {
		page, err := h.api.ListVPCAssociationAuthorizations(ctx, in, inRegion(region))
		if err != nil {
			return false, awsapi.NotFound(err, noSuchZone)
		}
		if slices.ContainsFunc(page.VPCs, func(v types.VPC) bool {
			return aws.ToString(v.VPCId) == a.vpc && string(v.VPCRegion) == a.region
		}) {
			return true, nil
		}
		if in.NextToken = page.NextToken; aws.ToString(in.NextToken) == "" {
			return false, nil
		}
	}
}

// Read returns the authorization's properties, or ErrNotFound when the zone doesn't authorize the VPC or Route 53 has
// no such zone.
func (h *VPCAssociationAuthorization) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	a, err := parseID(identifier)
	if err != nil {
		return nil, err
	}
	found, err := h.listed(ctx, region, a)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, native.ErrNotFound
	}
	return a.properties(), nil
}

// busy returns native.NotReady when Route 53 answered a change to the zone with err because another change to it is
// in progress, and err otherwise. An answer to a retry after an attempt that may have reached AWS isn't busy: that
// attempt may have applied the change, so awsapi.Rejected reports its outcome as unknown.
func busy(err error, zone string) error {
	if awsapi.HasCode(err, concurrentModification, priorRequestNotComplete) && !awsapi.Retried(err) {
		return &native.NotReady{Reason: fmt.Sprintf("the Route 53 hosted zone %q is changing", zone)}
	}
	return err
}

// Create authorizes the VPC to be associated with the zone, waits until a list shows it, and returns the identifier.
// It returns the identifier with every error but a rejection or a busy zone, because a create whose answer UCP didn't
// get may have made the authorization.
func (h *VPCAssociationAuthorization) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	a, ok, err := parse(request.Properties)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid("HostedZoneId, VPC/VPCId, and VPC/VPCRegion", "set")
	}
	_, err = h.api.CreateVPCAssociationAuthorization(ctx, &route53.CreateVPCAssociationAuthorizationInput{
		HostedZoneId: aws.String(a.zone),
		VPC:          a.sdkVPC(),
	}, inRegion(request.Region))
	if err == nil {
		// Without this, a deploy right after could list the zone before it shows the authorization, and create it
		// again.
		return a.String(), awsapi.Confirm(ctx, h.wait, confirmReads, confirmPause, fmt.Sprintf("the authorization %q", a.String()),
			func(ctx context.Context) (map[string]any, error) { return h.Read(ctx, request.Region, a.String()) },
			func(map[string]any) bool { return true })
	}
	err = awsapi.Rejected(busy(err, a.zone))
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || errors.As(err, new(*native.NotReady)) {
		return "", err
	}
	return a.String(), err
}

// Update changes nothing: every property identifies the authorization, so UCP rejects a change to any of them before
// it calls the handler.
func (h *VPCAssociationAuthorization) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := h.Identifier(request.Desired)
	return err
}

// Delete deletes the authorization. Route 53 answers a delete of an authorization the zone doesn't have, or of a zone
// it doesn't have, with not found. Deleting the authorization doesn't disassociate a VPC already associated with the
// zone.
func (h *VPCAssociationAuthorization) Delete(ctx context.Context, region string, identifier string) error {
	a, err := parseID(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DeleteVPCAssociationAuthorization(ctx, &route53.DeleteVPCAssociationAuthorizationInput{
		HostedZoneId: aws.String(a.zone),
		VPC:          a.sdkVPC(),
	}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(busy(err, a.zone), noSuchZone, authorizationNotFound))
}

// List is not supported: Route 53 lists authorizations only by hosted zone (native.ListParent). UCP calls it only for
// types it can list in a region.
func (h *VPCAssociationAuthorization) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", authorizationType)
}

// Progress reads whether Route 53 lists the authorization. A create is done once it is listed, and returns ErrNotFound
// until then, so UCP reads again while Route 53 may not list a new one yet (native.Options.CreateVisibility). A delete
// is done, with ErrNotFound, once it is no longer listed or the zone is gone. An update changes nothing, so it is
// done.
func (h *VPCAssociationAuthorization) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if op == native.OperationUpdate {
		return native.Progress{Done: true}, nil
	}
	if _, err := h.Read(ctx, region, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "authorized", Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: "authorized"}, nil
}
