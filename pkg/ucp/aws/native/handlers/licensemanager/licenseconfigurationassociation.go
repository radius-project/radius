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

// Package licensemanager has the native handler for AWS License Manager license configuration associations, which
// have no CloudFormation type.
package licensemanager

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager/types"
	"github.com/aws/smithy-go"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const associationType = "AWS::LicenseManager::LicenseConfigurationAssociation"

// API is the part of the License Manager client LicenseConfigurationAssociation uses.
type API interface {
	UpdateLicenseSpecificationsForResource(ctx context.Context, params *licensemanager.UpdateLicenseSpecificationsForResourceInput, optFns ...func(*licensemanager.Options)) (*licensemanager.UpdateLicenseSpecificationsForResourceOutput, error)
	ListLicenseSpecificationsForResource(ctx context.Context, params *licensemanager.ListLicenseSpecificationsForResourceInput, optFns ...func(*licensemanager.Options)) (*licensemanager.ListLicenseSpecificationsForResourceOutput, error)
}

// EC2API is the part of the EC2 client LicenseConfigurationAssociation uses to read the state of the resource, when
// License Manager's answer doesn't say whether the resource is gone or busy.
type EC2API interface {
	DescribeImages(ctx context.Context, params *ec2.DescribeImagesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error)
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	DescribeHosts(ctx context.Context, params *ec2.DescribeHostsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeHostsOutput, error)
}

var (
	_ native.Handler           = (*LicenseConfigurationAssociation)(nil)
	_ native.IdentifierEncoder = (*LicenseConfigurationAssociation)(nil)
	_ native.Validator         = (*LicenseConfigurationAssociation)(nil)
	_ native.CreateChecker     = (*LicenseConfigurationAssociation)(nil)

	inRegion    = awsapi.InRegion[licensemanager.Options]
	ec2InRegion = awsapi.InRegion[ec2.Options]

	// resourceArn is the form of a resource License Manager associates, as AWS lists it: an AMI, whose ARN has no
	// account, or an instance or a Dedicated Host, whose ARN has the owner's account. AWS also takes an AMI's ARN with
	// the account, which names the same AMI, so the handler takes one form only, and one association has one
	// identifier. Its groups are the ID of an AMI, an instance, or a host, one of which is set.
	resourceArn = regexp.MustCompile(`^arn:aws[a-z-]*:ec2:[a-z0-9-]+:(?::image/(ami-[0-9a-f]{8}(?:[0-9a-f]{9})?)|[0-9]{12}:instance/(i-[0-9a-f]{8}(?:[0-9a-f]{9})?)|[0-9]{12}:dedicated-host/(h-[0-9a-f]{8}(?:[0-9a-f]{9})?))$`)

	// configurationArn is the form of a license configuration's ARN, in lowercase, as AWS takes it.
	configurationArn = regexp.MustCompile(`^arn:aws[a-z-]*:license-manager:[a-z0-9-]+:[0-9]{12}:license-configuration:lic-[0-9a-f]{32}$`)
)

const (
	// crossAccount is the only AmiAssociationScope AWS takes, and only for an AMI.
	crossAccount = "cross-account"

	// invalidValue is the code AWS answers most errors with, including a read of a resource License Manager has never
	// tracked or that doesn't exist, and a removal for a resource that is gone. conflict is the code of a change AWS
	// can't make while another change of the same resource's license configurations runs, which the API reference
	// says to try again. invalidState is the code of a resource whose state AWS can't change, such as an instance
	// shutting down, and also of a change while another one runs, as runs against real AWS showed.
	invalidValue = "InvalidParameterValueException"
	conflict     = "ConflictException"
	invalidState = "InvalidResourceStateException"

	// rateLimit is License Manager's code for limiting the rate of calls. AWS answers it with status 400, and the SDK
	// doesn't know it as a throttle, so it neither retries it nor marks it as one (see rateLimited).
	rateLimit = "RateLimitExceededException"

	// readyTimeout is how long UCP waits for another change of the resource's license configurations to finish. Such
	// a change took a second or two in runs against real AWS.
	readyTimeout = 5 * time.Minute

	// createVisibility is how long after the change AWS may still not list the association
	// (native.Options.CreateVisibility). AWS listed it at once in runs against real AWS, and its docs don't say, so
	// this is a margin, not a measurement.
	createVisibility = 15 * time.Second
)

// LicenseConfigurationAssociation serves AWS::LicenseManager::LicenseConfigurationAssociation: a License Manager
// license configuration associated with an AMI, an instance, or a Dedicated Host, with
// UpdateLicenseSpecificationsForResource. Its identifier is ResourceArn and LicenseConfigurationArn joined with "|",
// which the template gives. AWS changes AmiAssociationScope only by removing the association and adding it again, so
// every property is create-only. Adding an association AWS already has with the same scope changes nothing, and so
// does removing one AWS doesn't have, so the SDK's retries are safe.
type LicenseConfigurationAssociation struct {
	api API
	ec2 EC2API
}

// NewLicenseConfigurationAssociation returns the handler for License Manager license configuration associations.
func NewLicenseConfigurationAssociation(api API, ec2API EC2API) *LicenseConfigurationAssociation {
	return &LicenseConfigurationAssociation{api: api, ec2: ec2API}
}

// TypeName returns AWS::LicenseManager::LicenseConfigurationAssociation.
func (h *LicenseConfigurationAssociation) TypeName() string {
	return associationType
}

// Options returns how UCP uses the handler.
func (h *LicenseConfigurationAssociation) Options() native.Options {
	return native.Options{
		List:             native.ListParent,
		Recovery:         native.RecoverByIdentifier,
		ReadyTimeout:     readyTimeout,
		CreateVisibility: createVisibility,
	}
}

// rules are the rules of the identifier's values, so UCP rejects one AWS wouldn't take, such as "", before any AWS
// call.
var rules = []awsapi.StringRule{
	{Name: "ResourceArn", Want: "the ARN of an AMI, such as arn:aws:ec2:us-west-2::image/ami-0123456789abcdef0, or of an instance or a Dedicated Host with its account", Valid: resourceArn.MatchString},
	{Name: "LicenseConfigurationArn", Want: "the ARN of a license configuration, in lowercase", Valid: configurationArn.MatchString},
}

// Identifier checks the template's ResourceArn and LicenseConfigurationArn, so UCP rejects one AWS wouldn't take
// before any AWS call, and returns them joined with "|", or "" when the template leaves either out.
func (h *LicenseConfigurationAssociation) Identifier(properties map[string]any) (string, error) {
	if err := awsapi.CheckStrings(associationType, properties, rules...); err != nil {
		return "", err
	}
	resource, configuration := awsapi.String(properties, "ResourceArn"), awsapi.String(properties, "LicenseConfigurationArn")
	if resource == "" || configuration == "" {
		return "", nil
	}
	return resource + "|" + configuration, nil
}

// validate checks every value of a template, so UCP rejects one AWS wouldn't take before any AWS call, and returns its
// identifier, or "" when the template leaves out a property of it. AmiAssociationScope isn't part of the identifier,
// so an `existing` lookup doesn't check it.
func (h *LicenseConfigurationAssociation) validate(properties map[string]any) (string, error) {
	identifier, err := h.Identifier(properties)
	if err != nil {
		return "", err
	}
	// UCP compares an empty create-only value as the same as none, so the handler sends none for an empty scope.
	if scope := properties["AmiAssociationScope"]; scope != nil && scope != "" && scope != crossAccount {
		return "", awsapi.Invalid(associationType, "AmiAssociationScope", crossAccount)
	}
	resource := awsapi.String(properties, "ResourceArn")
	if resource != "" && awsapi.String(properties, "AmiAssociationScope") != "" && !strings.Contains(resource, ":image/") {
		return "", awsapi.Invalid(associationType, "AmiAssociationScope", "left out for a resource that isn't an AMI")
	}
	return identifier, nil
}

// Validate checks every value of a template before UCP reads AWS or saves anything for it.
func (h *LicenseConfigurationAssociation) Validate(properties map[string]any) error {
	_, err := h.validate(properties)
	return err
}

// split returns the resource ARN and the license configuration ARN of an identifier.
func (h *LicenseConfigurationAssociation) split(identifier string) (string, string, error) {
	resource, configuration, _ := strings.Cut(identifier, "|")
	if checked, err := h.Identifier(map[string]any{"ResourceArn": resource, "LicenseConfigurationArn": configuration}); err != nil || checked != identifier {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be ResourceArn|LicenseConfigurationArn", identifier, associationType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return resource, configuration, nil
}

// Read returns the association's properties, or ErrNotFound when AWS doesn't list the license configuration for the
// resource. AWS answers a read of a resource it has never tracked, or one that doesn't exist, with
// InvalidParameterValueException. The first page's call sends only the resource's ARN, whose form the handler checked,
// so the handler takes that answer to it as not found. A later page's error, such as for its token, is AWS's error.
// License Manager limiting the rate of calls is a throttle, which UCP answers with 429 (see rateLimited).
func (h *LicenseConfigurationAssociation) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	properties, err := h.read(ctx, region, identifier)
	if awsapi.HasCode(err, rateLimit) {
		return nil, rateLimited(err)
	}
	return properties, err
}

// read is Read, with License Manager's RateLimitExceededException as AWS returned it.
func (h *LicenseConfigurationAssociation) read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	resource, configuration, err := h.split(identifier)
	if err != nil {
		return nil, err
	}
	var token *string
	for {
		page, err := h.api.ListLicenseSpecificationsForResource(ctx, &licensemanager.ListLicenseSpecificationsForResourceInput{
			ResourceArn: aws.String(resource),
			NextToken:   token,
		}, inRegion(region))
		switch {
		case err != nil && token == nil:
			return nil, awsapi.NotFound(err, invalidValue)
		case err != nil:
			return nil, err
		}
		for _, spec := range page.LicenseSpecifications {
			if aws.ToString(spec.LicenseConfigurationArn) != configuration {
				continue
			}
			properties := map[string]any{"ResourceArn": resource, "LicenseConfigurationArn": configuration}
			if scope := aws.ToString(spec.AmiAssociationScope); scope != "" {
				properties["AmiAssociationScope"] = scope
			}
			return properties, nil
		}
		if token = page.NextToken; token == nil {
			return nil, native.ErrNotFound
		}
	}
}

// resourceState returns the state EC2 reports for the resource, such as available, or "" when EC2 doesn't have it.
func (h *LicenseConfigurationAssociation) resourceState(ctx context.Context, region string, resource string) (string, error) {
	ids := resourceArn.FindStringSubmatch(resource)
	switch {
	case ids[1] != "":
		out, err := h.ec2.DescribeImages(ctx, &ec2.DescribeImagesInput{ImageIds: ids[1:2], IncludeDisabled: aws.Bool(true)}, ec2InRegion(region))
		if err != nil || len(out.Images) == 0 {
			return "", ignoreCode(err, "InvalidAMIID.NotFound")
		}
		return string(out.Images[0].State), nil
	case ids[2] != "":
		out, err := h.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: ids[2:3]}, ec2InRegion(region))
		if err != nil || len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 || out.Reservations[0].Instances[0].State == nil {
			return "", ignoreCode(err, "InvalidInstanceID.NotFound")
		}
		return string(out.Reservations[0].Instances[0].State.Name), nil
	}
	out, err := h.ec2.DescribeHosts(ctx, &ec2.DescribeHostsInput{HostIds: ids[3:4]}, ec2InRegion(region))
	if err != nil || len(out.Hosts) == 0 {
		return "", ignoreCode(err, "InvalidHostID.NotFound")
	}
	return string(out.Hosts[0].State), nil
}

// ignoreCode returns nil when err is an AWS API error with the code, and err otherwise.
func ignoreCode(err error, code string) error {
	if awsapi.HasCode(err, code) {
		return nil
	}
	return err
}

// gone reports whether EC2 no longer has the resource, by the state resourceState returned.
func gone(state string) bool {
	return slices.Contains([]string{"", string(ec2types.ImageStateDeregistered), string(ec2types.InstanceStateNameTerminated),
		string(ec2types.AllocationStateReleased), string(ec2types.AllocationStateReleasedPermanentFailure)}, state)
}

// settled reports whether the resource is in a state License Manager changes, by the state resourceState returned:
// an available AMI or Dedicated Host, or a running or stopped instance.
func settled(state string) bool {
	return slices.Contains([]string{string(ec2types.ImageStateAvailable), string(ec2types.InstanceStateNameRunning),
		string(ec2types.InstanceStateNameStopped)}, state)
}

// change sends one add or remove of a license configuration for the resource, and sorts AWS's answer when no earlier
// attempt of the call may have reached AWS:
//   - AWS rejects a change while another change of the resource's license configurations runs, with
//     ConflictException, which the API reference says to try again, so the resource is busy. AWS sometimes answers
//     that with InvalidResourceStateException too, which is also its answer for a resource in a state it never
//     changes, such as an instance shutting down, so that answer is busy only while EC2 reports the resource settled.
//   - AWS keeps listing the associations of an AMI deregistered outside Radius, and answers their removal with
//     InvalidParameterValueException, so that answer to a removal is not found only while EC2 reports the resource
//     gone.
//
// Otherwise AWS's answer stands.
func (h *LicenseConfigurationAssociation) change(ctx context.Context, region string, input *licensemanager.UpdateLicenseSpecificationsForResourceInput) error {
	resource := aws.ToString(input.ResourceArn)
	_, err := h.api.UpdateLicenseSpecificationsForResource(ctx, input, inRegion(region))
	switch {
	case awsapi.HasCode(err, rateLimit):
		return rateLimited(err)
	case err == nil || awsapi.Retried(err):
	case awsapi.HasCode(err, conflict):
		return &native.NotReady{Reason: fmt.Sprintf("License Manager is changing the license configurations of %q", resource)}
	case awsapi.HasCode(err, invalidState):
		if state, readErr := h.resourceState(ctx, region, resource); readErr == nil && settled(state) {
			return &native.NotReady{Reason: fmt.Sprintf("License Manager is changing the license configurations of %q", resource)}
		}
	case awsapi.HasCode(err, invalidValue) && len(input.RemoveLicenseSpecifications) > 0:
		if state, readErr := h.resourceState(ctx, region, resource); readErr == nil && gone(state) {
			return fmt.Errorf("%w: EC2 no longer has %s: %w", native.ErrNotFound, resource, err)
		}
	}
	return awsapi.Rejected(err)
}

// rateLimited returns err, License Manager limiting the rate of calls, as a throttle, which UCP answers with 429 and
// the deployment engine retries. AWS changed nothing, unless an earlier attempt the SDK sent may have reached it.
func rateLimited(err error) error {
	outcome := native.OutcomeRejected
	if awsapi.Retried(err) {
		outcome = native.OutcomeUnknown
	}
	return &native.Failure{Message: "AWS limited the rate of calls. Deploy again later: " + err.Error(), Throttled: true, Outcome: outcome}
}

// throttledRead returns err, License Manager limiting the rate of a read, as an error UCP knows as an AWS throttle and
// answers with 429: it has the code ThrottlingException, which the SDK lists as a throttle, and wraps err. It isn't a
// native.Failure, so it never ends an operation.
func throttledRead(err error) error {
	return fmt.Errorf("%w: %w", &smithy.GenericAPIError{Code: "ThrottlingException", Message: "AWS limited the rate of calls", Fault: smithy.FaultClient}, err)
}

// Create associates the license configuration with the resource.
func (h *LicenseConfigurationAssociation) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier, err := h.validate(request.Properties)
	if err != nil {
		return "", err
	}
	if identifier == "" {
		return "", awsapi.Invalid(associationType, "ResourceArn and LicenseConfigurationArn", "set")
	}
	resource, configuration, _ := strings.Cut(identifier, "|")
	spec := types.LicenseSpecification{LicenseConfigurationArn: aws.String(configuration)}
	if scope := awsapi.String(request.Properties, "AmiAssociationScope"); scope != "" {
		spec.AmiAssociationScope = aws.String(scope)
	}
	err = h.change(ctx, request.Region, &licensemanager.UpdateLicenseSpecificationsForResourceInput{
		ResourceArn:              aws.String(resource),
		AddLicenseSpecifications: []types.LicenseSpecification{spec},
	})
	var failure *native.Failure
	var notReady *native.NotReady
	if errors.As(err, &notReady) || errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected ||
		!errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	// AWS may have associated the license configuration when it didn't reject the call, such as when the response
	// was lost.
	return identifier, err
}

// Update changes nothing: every property is create-only, so UCP rejects a change to any of them before it calls the
// handler.
func (h *LicenseConfigurationAssociation) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := h.validate(request.Desired)
	return err
}

// Delete removes the license configuration from the resource. AWS answers a removal it has nothing to remove for with
// success, so the handler reads the association first to tell a delete that found nothing.
func (h *LicenseConfigurationAssociation) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.Read(ctx, region, identifier); err != nil {
		return err
	}
	resource, configuration, _ := strings.Cut(identifier, "|")
	return h.change(ctx, region, &licensemanager.UpdateLicenseSpecificationsForResourceInput{
		ResourceArn:                 aws.String(resource),
		RemoveLicenseSpecifications: []types.LicenseSpecification{{LicenseConfigurationArn: aws.String(configuration)}},
	})
}

// MadeByCreate reports whether the association AWS has is what a create of properties made: one with the create's
// AmiAssociationScope (native.CreateChecker). AWS answers an add of an association it has with another scope with
// InvalidParameterValueException, so an association another writer made with another scope, before or after a create
// whose answer UCP lost, isn't the create's.
func (h *LicenseConfigurationAssociation) MadeByCreate(ctx context.Context, region string, identifier string, properties map[string]any) (bool, error) {
	got, err := h.Read(ctx, region, identifier)
	if err != nil {
		return false, err
	}
	return awsapi.String(got, "AmiAssociationScope") == awsapi.String(properties, "AmiAssociationScope"), nil
}

// List returns an error: AWS lists associations only for one resource or one license configuration, and the list
// for a license configuration left out an instance's association in a run against real AWS.
func (h *LicenseConfigurationAssociation) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", associationType)
}

// Progress reads the association. A create is done once AWS lists it, and a delete once it no longer does. UCP's
// worker takes a *native.Failure from Progress as the operation's end, so a read License Manager throttles is
// throttledRead's error, not rateLimited's failure: the worker reads again later, and a create or delete AWS accepted
// still finishes.
func (h *LicenseConfigurationAssociation) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if _, err := h.read(ctx, region, identifier); awsapi.HasCode(err, rateLimit) {
		return native.Progress{}, throttledRead(err)
	} else if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "associated", Waiting: "removed"}, nil
	}
	return native.Progress{Done: true, State: "associated"}, nil
}
