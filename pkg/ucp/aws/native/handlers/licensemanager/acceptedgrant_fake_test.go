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

package licensemanager

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslicensemanager "github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// grantTestAccount is the account that accepts, and grantTestGrantor the account that gives the grants.
	grantTestAccount = "123456789012"
	grantTestGrantor = "210987654321"

	// grantTestARN and grantTestOther are grants pending acceptance by grantTestAccount, grantTestOutbound one
	// grantTestAccount gave another account, grantTestRejected one the account rejected, grantTestElsewhere one pending
	// acceptance whose home is another Region, and grantTestMissing one AWS doesn't have.
	grantTestARN       = "arn:aws:license-manager::210987654321:grant:g-0123456789abcdef0123456789abcde0"
	grantTestOther     = "arn:aws:license-manager::210987654321:grant:g-0123456789abcdef0123456789abcde1"
	grantTestOutbound  = "arn:aws:license-manager::123456789012:grant:g-0123456789abcdef0123456789abcde2"
	grantTestRejected  = "arn:aws:license-manager::210987654321:grant:g-0123456789abcdef0123456789abcde3"
	grantTestElsewhere = "arn:aws:license-manager::210987654321:grant:g-0123456789abcdef0123456789abcde4"
	grantTestMissing   = "arn:aws:license-manager::210987654321:grant:g-0123456789abcdef0123456789abcdef"
	grantTestLicense   = "arn:aws:license-manager::210987654321:license:l-0123456789abcdef0123456789abcdef"

	// grantRequestType keeps the fake's grants in the store, apart from the acceptances the handler serves.
	grantRequestType = "AWS::LicenseManager::Grant"

	// grantAcceptedMark is the status the fake keeps on a grant the account accepted. Its acceptance holds the status
	// AWS reports, and a grant whose acceptance the store no longer has was rejected outside Radius.
	grantAcceptedMark = "accepted"

	// grantInvalidParameter is the code of a value AWS doesn't take, such as a malformed ARN, and grantDenied of a call
	// by an account that isn't the grantee.
	grantInvalidParameter = "InvalidParameterValueException"
	grantDenied           = "AccessDeniedException"
)

// grantFault returns the client fault AWS returns with the code, with HTTP status 400, as the SDK returns it.
func grantFault(code string, message string) error {
	return &smithy.OperationError{
		ServiceID:     "License Manager",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// addGrants adds the fake's grants to store.
func addGrants(store *awsfake.CloudControl) {
	addGrant(store, grantTestARN, grantTestAccount, grantTestRegion, types.GrantStatusPendingAccept)
	addGrant(store, grantTestOther, grantTestAccount, grantTestRegion, types.GrantStatusPendingAccept)
	addGrant(store, grantTestOutbound, grantTestGrantor, grantTestRegion, types.GrantStatusPendingAccept)
	addGrant(store, grantTestRejected, grantTestAccount, grantTestRegion, types.GrantStatusRejected)
	addGrant(store, grantTestElsewhere, grantTestAccount, "us-east-1", types.GrantStatusPendingAccept)
}

// addGrant adds a grant of grantTestLicense to grantee, whose home is region, in status, to store.
func addGrant(store *awsfake.CloudControl, arn string, grantee string, region string, status types.GrantStatus) {
	store.Put(grantRequestType, arn, map[string]any{
		"Status":     string(status),
		"Grantee":    "arn:aws:iam::" + grantee + ":root",
		"HomeRegion": region,
		"Version":    1,
		"Name":       "grant-" + arn[len(arn)-2:],
	})
}

// grantFake is an in-memory License Manager and STS API for grants, which calls AWS as grantTestAccount in grantTestRegion.
// It keeps the acceptances in an awsfake store, in the type's property format, so the suite's Cloud Control sees the
// same resources, and the grants under grantRequestType. A grant whose acceptance the store has is accepted, with the
// acceptance's Status, and an accepted grant whose acceptance the store no longer has was rejected outside Radius. It
// follows the rules in acceptedGrantAPI, and where AWS's docs are silent it takes the side that is harder for the
// handler.
type grantFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, calls counts the calls of each, and
	// tokens maps a client token to the version it made and the parameters it was first sent with.
	errs   map[string]error
	calls  map[string]int
	tokens map[string]grantToken
}

// grantToken is a version CreateGrantVersion made with a client token, and the parameters it was sent with.
type grantToken struct {
	call    string
	version string
	status  types.GrantStatus
}

var (
	_ GrantAPI   = (*grantFake)(nil)
	_ AccountAPI = (*grantFake)(nil)

	// fakeGrantARN is the form of a grant ARN AWS takes. AWS answers any other value with
	// InvalidParameterValueException, and a grant of this form it doesn't have in the Region with ValidationException.
	fakeGrantARN = regexp.MustCompile(`^arn:aws:license-manager::[0-9]{12}:grant:g-[0-9a-f]+$`)
)

func newGrantFake(store *awsfake.CloudControl) *grantFake {
	return &grantFake{store: store, errs: map[string]error{}, calls: map[string]int{}, tokens: map[string]grantToken{}}
}

func (f *grantFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// status returns the status of the grant with the ARN.
func (f *grantFake) status(arn string) types.GrantStatus {
	if acceptance := f.store.Resource(acceptedGrantType, arn); acceptance != nil {
		if s := awsapi.String(acceptance, "Status"); s != "" {
			return types.GrantStatus(s)
		}
		return types.GrantStatusActive
	}
	s := awsapi.String(f.store.Resource(grantRequestType, arn), "Status")
	if s == grantAcceptedMark {
		return types.GrantStatusRejected
	}
	return types.GrantStatus(s)
}

// version returns the version of the grant with the ARN.
func (f *grantFake) version(arn string) int {
	// The store keeps resources as JSON, so the version comes back as a float64.
	v, _ := f.store.Resource(grantRequestType, arn)["Version"].(float64)
	return int(v)
}

// set gives the grant with the ARN status and its next version, and returns the version.
func (f *grantFake) set(arn string, status types.GrantStatus) string {
	request := f.store.Resource(grantRequestType, arn)
	version := f.version(arn) + 1
	request["Version"] = version
	if slices.Contains(grantAccepted, status) {
		request["Status"] = grantAcceptedMark
		f.store.Put(acceptedGrantType, arn, map[string]any{"GrantArn": arn, "Status": string(status)})
	} else {
		request["Status"] = string(status)
		f.store.Remove(acceptedGrantType, arn)
	}
	f.store.Put(grantRequestType, arn, request)
	return strconv.Itoa(version)
}

// grant returns the grant with the ARN as GetGrant does.
func (f *grantFake) grant(arn string) types.Grant {
	request := f.store.Resource(grantRequestType, arn)
	return types.Grant{
		GrantArn:            aws.String(arn),
		GrantName:           aws.String(awsapi.String(request, "Name")),
		GrantStatus:         f.status(arn),
		GranteePrincipalArn: aws.String(awsapi.String(request, "Grantee")),
		HomeRegion:          aws.String(awsapi.String(request, "HomeRegion")),
		LicenseArn:          aws.String(grantTestLicense),
		ParentArn:           aws.String(grantTestLicense),
		Version:             aws.String(strconv.Itoa(f.version(arn))),
		GrantedOperations:   []types.AllowedOperation{types.AllowedOperationCheckoutLicense, types.AllowedOperationListPurchasedLicenses},
	}
}

// lookup checks the ARN of a call that names one grant, and returns the grant's record.
func (f *grantFake) lookup(arn *string) (map[string]any, error) {
	if !fakeGrantARN.MatchString(aws.ToString(arn)) {
		return nil, grantFault(grantInvalidParameter, "Invalid grant ARN "+aws.ToString(arn)+".")
	}
	request := f.store.Resource(grantRequestType, *arn)
	if request == nil || request["HomeRegion"] != grantTestRegion {
		return nil, grantFault(grantInvalid, "Invalid grant ARN "+*arn+".")
	}
	return request, nil
}

// grantee checks that the account is the grantee of the grant whose record is request.
func grantee(request map[string]any, arn string) error {
	if request["Grantee"] != "arn:aws:iam::"+grantTestAccount+":root" {
		return grantFault(grantDenied, "Access to the grant "+arn+" is denied.")
	}
	return nil
}

func (f *grantFake) GetGrant(ctx context.Context, in *awslicensemanager.GetGrantInput, _ ...func(*awslicensemanager.Options)) (*awslicensemanager.GetGrantOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetGrant"); err != nil {
		return nil, err
	}
	if _, err := f.lookup(in.GrantArn); err != nil {
		return nil, err
	}
	g := f.grant(*in.GrantArn)
	return &awslicensemanager.GetGrantOutput{Grant: &g}, nil
}

func (f *grantFake) AcceptGrant(ctx context.Context, in *awslicensemanager.AcceptGrantInput, _ ...func(*awslicensemanager.Options)) (*awslicensemanager.AcceptGrantOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptGrant"); err != nil {
		return nil, err
	}
	request, err := f.lookup(in.GrantArn)
	if err != nil {
		return nil, err
	}
	arn := *in.GrantArn
	if err := grantee(request, arn); err != nil {
		return nil, err
	}
	if f.status(arn) != types.GrantStatusPendingAccept {
		return nil, grantFault(grantInvalid, "The grant "+arn+" can only be accepted while it is in PENDING_ACCEPT status")
	}
	version := f.set(arn, types.GrantStatusDisabled)
	return &awslicensemanager.AcceptGrantOutput{GrantArn: aws.String(arn), Status: types.GrantStatusDisabled, Version: aws.String(version)}, nil
}

func (f *grantFake) CreateGrantVersion(ctx context.Context, in *awslicensemanager.CreateGrantVersionInput, _ ...func(*awslicensemanager.Options)) (*awslicensemanager.CreateGrantVersionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateGrantVersion"); err != nil {
		return nil, err
	}
	token := aws.ToString(in.ClientToken)
	if token == "" {
		return nil, grantFault(grantInvalid, "1 validation error detected: Value at 'clientToken' failed to satisfy constraint: Member must satisfy regular expression pattern: \\S+")
	}
	request, err := f.lookup(in.GrantArn)
	if err != nil {
		return nil, err
	}
	arn := *in.GrantArn
	call := fmt.Sprintf("%s %s %s %s %v", arn, in.Status, aws.ToString(in.SourceVersion), aws.ToString(in.GrantName), in.AllowedOperations)
	if first, ok := f.tokens[token]; ok {
		if first.call != call {
			return nil, grantFault(grantInvalid, "The provided ClientToken was previously used with different request parameters. Please try again with a new ClientToken")
		}
		return &awslicensemanager.CreateGrantVersionOutput{GrantArn: aws.String(arn), Status: first.status, Version: aws.String(first.version)}, nil
	}
	if err := grantee(request, arn); err != nil {
		return nil, err
	}
	current := f.status(arn)
	switch {
	case in.Status != "" && !slices.Contains(grantAccepted, in.Status):
		return nil, grantFault(grantInvalid, "Grant status is only allowed to be update to [ACTIVE, DISABLED].")
	case !slices.Contains(grantAccepted, current):
		return nil, grantFault(grantInvalid, "Cannot update the current state of the grant for the status: "+string(current)+".")
	case in.SourceVersion != nil && *in.SourceVersion != strconv.Itoa(f.version(arn)):
		return nil, grantFault(grantInvalid, "Source version mismatch, please retry with the latest resource version populated.")
	case in.Status == "" || in.Status == current:
		return nil, grantFault(grantInvalid, "No changes were detected in the request, please update and try again.")
	}
	version := f.set(arn, in.Status)
	f.tokens[token] = grantToken{call: call, version: version, status: in.Status}
	return &awslicensemanager.CreateGrantVersionOutput{GrantArn: aws.String(arn), Status: in.Status, Version: aws.String(version)}, nil
}

func (f *grantFake) RejectGrant(ctx context.Context, in *awslicensemanager.RejectGrantInput, _ ...func(*awslicensemanager.Options)) (*awslicensemanager.RejectGrantOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RejectGrant"); err != nil {
		return nil, err
	}
	request, err := f.lookup(in.GrantArn)
	if err != nil {
		return nil, err
	}
	arn := *in.GrantArn
	if err := grantee(request, arn); err != nil {
		return nil, err
	}
	if current := f.status(arn); current != types.GrantStatusPendingAccept && !slices.Contains(grantAccepted, current) {
		return nil, grantFault(grantInvalid, "Grants can only be rejected in [PENDING_ACCEPT, DISABLED] status.")
	}
	version := f.set(arn, types.GrantStatusRejected)
	return &awslicensemanager.RejectGrantOutput{GrantArn: aws.String(arn), Status: types.GrantStatusRejected, Version: aws.String(version)}, nil
}

// grantFilters are the filters of ListReceivedGrants AWS supports.
var grantFilters = []string{"ProductSKU", "LicenseIssuerName", "LicenseArn", "GrantStatus", "GranterAccountId"}

func (f *grantFake) ListReceivedGrants(ctx context.Context, in *awslicensemanager.ListReceivedGrantsInput, _ ...func(*awslicensemanager.Options)) (*awslicensemanager.ListReceivedGrantsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListReceivedGrants"); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 1 || *in.MaxResults > 100) {
		return nil, grantFault(grantInvalidParameter, fmt.Sprintf("Invalid parameter value %d for maxResults", *in.MaxResults))
	}
	for _, filter := range in.Filters {
		if !slices.Contains(grantFilters, aws.ToString(filter.Name)) {
			return nil, grantFault(grantInvalid, aws.ToString(filter.Name)+" is not a supported filter.")
		}
		if aws.ToString(filter.Name) != "GrantStatus" {
			return nil, fmt.Errorf("the fake doesn't support the filter %s", aws.ToString(filter.Name))
		}
	}
	matched := []types.Grant{}
	for _, arn := range f.store.List(grantRequestType) {
		g := f.grant(arn)
		if aws.ToString(g.GranteePrincipalArn) != "arn:aws:iam::"+grantTestAccount+":root" {
			continue
		}
		matches := true
		for _, filter := range in.Filters {
			matches = matches && slices.Contains(filter.Values, string(g.GrantStatus))
		}
		if matches {
			matched = append(matched, g)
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
			return nil, grantFault(grantInvalid, "Invalid NextToken.")
		}
	}
	end := min(start+limit, len(matched))
	out := &awslicensemanager.ListReceivedGrantsOutput{Grants: matched[start:end]}
	if end < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

// GetCallerIdentity returns grantTestAccount, as STS does for the caller.
func (f *grantFake) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(grantTestAccount)}, nil
}
