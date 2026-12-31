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
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
)

const (
	testAccount = "123456789012"

	// testAmi, testInstance, and testHost are resources of the fake, and testMissingAmi an AMI it doesn't have.
	testAmi        = "arn:aws:ec2:us-west-2::image/ami-0123456789abcdef0"
	testInstance   = "arn:aws:ec2:us-west-2:" + testAccount + ":instance/i-0123456789abcdef0"
	testHost       = "arn:aws:ec2:us-west-2:" + testAccount + ":dedicated-host/h-0123456789abcdef0"
	testMissingAmi = "arn:aws:ec2:us-west-2::image/ami-0fffffffffffffff0"

	// testConfig and testOther are available license configurations of the fake, testDisabled a disabled one,
	// testLimited one with a hard limit of one license, and testMissingConfig one it doesn't have.
	testConfig        = "arn:aws:license-manager:us-west-2:" + testAccount + ":license-configuration:lic-0123456789abcdef0123456789abcdef"
	testOther         = "arn:aws:license-manager:us-west-2:" + testAccount + ":license-configuration:lic-1123456789abcdef0123456789abcdef"
	testDisabled      = "arn:aws:license-manager:us-west-2:" + testAccount + ":license-configuration:lic-2123456789abcdef0123456789abcdef"
	testLimited       = "arn:aws:license-manager:us-west-2:" + testAccount + ":license-configuration:lic-3123456789abcdef0123456789abcdef"
	testMissingConfig = "arn:aws:license-manager:us-west-2:" + testAccount + ":license-configuration:lic-f123456789abcdef0123456789abcdef"

	// resourceStoreType, configStoreType, and trackedStoreType keep the fake's EC2 resources, license configurations,
	// and the resources License Manager tracks in the store, apart from the associations the handler serves.
	resourceStoreType = "AWS::EC2::LicensedResource"
	configStoreType   = "AWS::LicenseManager::LicenseConfiguration"
	trackedStoreType  = "AWS::LicenseManager::TrackedResource"

	// perResource is how many license configurations AWS associates with one resource.
	perResource = 10

	// licenseUsage is the code of an association that needs more licenses than a hard limit allows.
	licenseUsage = "LicenseUsageException"
)

// fault returns the client fault AWS returns with the code.
func fault(code string, message string) error {
	return &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient}
}

// addResources adds the fake's resources and license configurations to store.
func addResources(store *awsfake.CloudControl) {
	for arn, state := range map[string]string{testAmi: "available", testInstance: "running", testHost: "available"} {
		store.Put(resourceStoreType, arn, map[string]any{"State": state})
	}
	for arn, config := range map[string]map[string]any{
		testConfig:   {"Status": "AVAILABLE"},
		testOther:    {"Status": "AVAILABLE"},
		testDisabled: {"Status": "DISABLED"},
		testLimited:  {"Status": "AVAILABLE", "HardLimit": 1},
	} {
		store.Put(configStoreType, arn, config)
	}
}

// fakeAPI is an in-memory License Manager API for license configuration associations. It keeps them in an awsfake
// store, in the type's property format, so the suite's Cloud Control sees the same resources. It follows the rules in
// associationAPI, and where AWS's docs are silent it takes the side that is harder for the handler: a resource it
// holds rejects every change with ConflictException, or InvalidResourceStateException, until it is released, a
// resource License Manager has never tracked can't be read, and a resource that is gone still lists its
// associations, which can't be removed. It also serves the EC2 reads of the resources' state.
type fakeAPI struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// busy maps a resource whose license configurations another change is changing to the code AWS answers a change
	// of it with.
	busy map[string]string

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var (
	_ API    = (*fakeAPI)(nil)
	_ EC2API = (*fakeAPI)(nil)
)

func newFakeAPI(store *awsfake.CloudControl) *fakeAPI {
	return &fakeAPI{store: store, busy: map[string]string{}, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *fakeAPI) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// hold makes the resource busy with another change until the returned function releases it. AWS answers a change of
// it with ConflictException, or with code when it is given.
func (f *fakeAPI) hold(resource string, code ...string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.busy[resource] = append(code, conflict)[0]
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.busy, resource)
	}
}

// associations returns the license configurations associated with the resource, sorted.
func (f *fakeAPI) associations(resource string) []string {
	out := []string{}
	for _, id := range f.store.List(associationType) {
		if r, config, _ := strings.Cut(id, "|"); r == resource {
			out = append(out, config)
		}
	}
	slices.Sort(out)
	return out
}

// used returns how many resources other than AMIs use the license configuration's licenses.
func (f *fakeAPI) used(config string) int {
	n := 0
	for _, id := range f.store.List(associationType) {
		if r, c, _ := strings.Cut(id, "|"); c == config && !strings.Contains(r, ":image/") {
			n++
		}
	}
	return n
}

// check returns the error AWS answers a license specification of the change with, or nil.
func (f *fakeAPI) check(resource string, spec types.LicenseSpecification, add bool) error {
	arn := aws.ToString(spec.LicenseConfigurationArn)
	config := f.store.Resource(configStoreType, arn)
	switch {
	case config == nil:
		return fault(invalidValue, "LicenseConfigurationArns contains an invalid ARN.")
	case !add && spec.AmiAssociationScope != nil:
		return fault(invalidValue, "Cannot specify ami-association-scope for remove license configuration ARN "+arn+".")
	case !add:
		return nil
	case spec.AmiAssociationScope != nil && *spec.AmiAssociationScope != crossAccount:
		return fault(invalidValue, "Invalid AMI association scope provided for the request.")
	case spec.AmiAssociationScope != nil && !strings.Contains(resource, ":image/"):
		return fault(invalidValue, "Resource "+resource+" cannot use ami-association-scope. Only ResourceType AMI can use ami-association-scope.")
	case config["Status"] != "AVAILABLE":
		return fault(invalidValue, "License configuration status is not valid.")
	}
	if existing := f.store.Resource(associationType, resource+"|"+arn); existing != nil {
		if awsString(existing["AmiAssociationScope"]) != aws.ToString(spec.AmiAssociationScope) {
			return fault(invalidValue, "License configuration ARN "+arn+" is already associated with an AMI. To change the ami association scope, disassociate the license first and try to associate with the intended scope.")
		}
		return nil
	}
	if limit, ok := config["HardLimit"]; ok && !strings.Contains(resource, ":image/") && float64(f.used(arn)) >= toFloat(limit) {
		return fault(licenseUsage, "Not enough licenses are available.")
	}
	if len(f.associations(resource)) >= perResource {
		return fault(invalidValue, "The resource has the most license configurations it can have.")
	}
	return nil
}

// toFloat returns a number the store holds, which may have gone through JSON.
func toFloat(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case float64:
		return n
	}
	return 0
}

func awsString(v any) string {
	s, _ := v.(string)
	return s
}

func (f *fakeAPI) UpdateLicenseSpecificationsForResource(ctx context.Context, in *licensemanager.UpdateLicenseSpecificationsForResourceInput, _ ...func(*licensemanager.Options)) (*licensemanager.UpdateLicenseSpecificationsForResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateLicenseSpecificationsForResource"); err != nil {
		return nil, err
	}
	resource := aws.ToString(in.ResourceArn)
	stored := f.store.Resource(resourceStoreType, resource)
	switch state := awsString(stored["State"]); {
	case !resourceArn.MatchString(resource) || stored == nil || gone(state):
		return nil, fault(invalidValue, "Invalid EC2 resource id "+resource)
	case state == "shutting-down":
		return nil, fault(invalidState, "License Manager cannot allocate a license to a resource in state "+state+".")
	case f.busy[resource] != "":
		return nil, fault(f.busy[resource], "A conflict occurred with another request while changing license association status for resource %s. Please try again.")
	}
	for _, spec := range in.AddLicenseSpecifications {
		if err := f.check(resource, spec, true); err != nil {
			return nil, err
		}
	}
	for _, spec := range in.RemoveLicenseSpecifications {
		if err := f.check(resource, spec, false); err != nil {
			return nil, err
		}
	}
	for _, spec := range in.RemoveLicenseSpecifications {
		f.store.Remove(associationType, resource+"|"+aws.ToString(spec.LicenseConfigurationArn))
	}
	for _, spec := range in.AddLicenseSpecifications {
		properties := map[string]any{"ResourceArn": resource, "LicenseConfigurationArn": aws.ToString(spec.LicenseConfigurationArn)}
		if spec.AmiAssociationScope != nil {
			properties["AmiAssociationScope"] = *spec.AmiAssociationScope
		}
		f.store.Put(associationType, resource+"|"+aws.ToString(spec.LicenseConfigurationArn), properties)
		f.store.Put(trackedStoreType, resource, map[string]any{})
	}
	return &licensemanager.UpdateLicenseSpecificationsForResourceOutput{}, nil
}

func (f *fakeAPI) ListLicenseSpecificationsForResource(ctx context.Context, in *licensemanager.ListLicenseSpecificationsForResourceInput, _ ...func(*licensemanager.Options)) (*licensemanager.ListLicenseSpecificationsForResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListLicenseSpecificationsForResource"); err != nil {
		return nil, err
	}
	resource := aws.ToString(in.ResourceArn)
	// AWS keeps listing the associations of a resource it tracked after the resource is gone.
	if f.store.Resource(trackedStoreType, resource) == nil {
		return nil, fault(invalidValue, "Resource ARN is invalid "+resource+".")
	}
	limit := perResource
	if in.MaxResults != nil {
		if *in.MaxResults < 1 || *in.MaxResults > 10 {
			return nil, fault(invalidValue, "Invalid parameter value. Valid range is from 1 to 10 for MaxResults")
		}
		limit = int(*in.MaxResults)
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil {
			return nil, fault(invalidValue, "Invalid NextToken")
		}
	}
	configs := f.associations(resource)
	out := &licensemanager.ListLicenseSpecificationsForResourceOutput{LicenseSpecifications: []types.LicenseSpecification{}}
	for i := start; i < len(configs) && i < start+limit; i++ {
		stored := f.store.Resource(associationType, resource+"|"+configs[i])
		spec := types.LicenseSpecification{LicenseConfigurationArn: aws.String(configs[i])}
		if scope := awsString(stored["AmiAssociationScope"]); scope != "" {
			spec.AmiAssociationScope = aws.String(scope)
		}
		out.LicenseSpecifications = append(out.LicenseSpecifications, spec)
	}
	if start+limit < len(configs) {
		out.NextToken = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
}

// ec2Resource returns the ARN and the stored properties of the fake's EC2 resource with the ID, or nil.
func (f *fakeAPI) ec2Resource(id string) (string, map[string]any) {
	for _, arn := range f.store.List(resourceStoreType) {
		if strings.HasSuffix(arn, "/"+id) {
			return arn, f.store.Resource(resourceStoreType, arn)
		}
	}
	return "", nil
}

func (f *fakeAPI) DescribeImages(ctx context.Context, in *ec2.DescribeImagesInput, _ ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeImages"); err != nil {
		return nil, err
	}
	out := &ec2.DescribeImagesOutput{}
	for _, id := range in.ImageIds {
		_, stored := f.ec2Resource(id)
		state := awsString(stored["State"])
		switch {
		case stored == nil:
			return nil, fault("InvalidAMIID.NotFound", "The image id '["+id+"]' does not exist")
		case state == "deregistered", state == "disabled" && !aws.ToBool(in.IncludeDisabled):
			continue
		}
		out.Images = append(out.Images, ec2types.Image{ImageId: aws.String(id), State: ec2types.ImageState(state)})
	}
	return out, nil
}

func (f *fakeAPI) DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeInstances"); err != nil {
		return nil, err
	}
	out := &ec2.DescribeInstancesOutput{}
	for _, id := range in.InstanceIds {
		_, stored := f.ec2Resource(id)
		if stored == nil {
			return nil, fault("InvalidInstanceID.NotFound", "The instance ID '"+id+"' does not exist")
		}
		out.Reservations = append(out.Reservations, ec2types.Reservation{Instances: []ec2types.Instance{{
			InstanceId: aws.String(id),
			State:      &ec2types.InstanceState{Name: ec2types.InstanceStateName(awsString(stored["State"]))},
		}}})
	}
	return out, nil
}

func (f *fakeAPI) DescribeHosts(ctx context.Context, in *ec2.DescribeHostsInput, _ ...func(*ec2.Options)) (*ec2.DescribeHostsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeHosts"); err != nil {
		return nil, err
	}
	out := &ec2.DescribeHostsOutput{}
	for _, id := range in.HostIds {
		_, stored := f.ec2Resource(id)
		if stored == nil {
			return nil, fault("InvalidHostID.NotFound", "The host ID '"+id+"' does not exist")
		}
		out.Hosts = append(out.Hosts, ec2types.Host{HostId: aws.String(id), State: ec2types.AllocationState(awsString(stored["State"]))})
	}
	return out, nil
}
