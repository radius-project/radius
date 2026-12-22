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

package sagemaker

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker/types"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const hubReferenceType = "AWS::SageMaker::HubContentReference"

// HubAPI is the part of the SageMaker client HubContentReference uses.
type HubAPI interface {
	CreateHubContentReference(ctx context.Context, params *sagemaker.CreateHubContentReferenceInput, optFns ...func(*sagemaker.Options)) (*sagemaker.CreateHubContentReferenceOutput, error)
	DescribeHubContent(ctx context.Context, params *sagemaker.DescribeHubContentInput, optFns ...func(*sagemaker.Options)) (*sagemaker.DescribeHubContentOutput, error)
	UpdateHubContentReference(ctx context.Context, params *sagemaker.UpdateHubContentReferenceInput, optFns ...func(*sagemaker.Options)) (*sagemaker.UpdateHubContentReferenceOutput, error)
	DeleteHubContentReference(ctx context.Context, params *sagemaker.DeleteHubContentReferenceInput, optFns ...func(*sagemaker.Options)) (*sagemaker.DeleteHubContentReferenceOutput, error)
	AddTags(ctx context.Context, params *sagemaker.AddTagsInput, optFns ...func(*sagemaker.Options)) (*sagemaker.AddTagsOutput, error)
	DeleteTags(ctx context.Context, params *sagemaker.DeleteTagsInput, optFns ...func(*sagemaker.Options)) (*sagemaker.DeleteTagsOutput, error)
	ListTags(ctx context.Context, params *sagemaker.ListTagsInput, optFns ...func(*sagemaker.Options)) (*sagemaker.ListTagsOutput, error)
}

var (
	_ native.Handler           = (*HubContentReference)(nil)
	_ native.IdentifierEncoder = (*HubContentReference)(nil)
	_ native.Validator         = (*HubContentReference)(nil)

	// hubNamePattern is the form of a hub's name and of a hub content's name: 1 to 63 letters, digits, and hyphens,
	// starting and ending with a letter or digit.
	hubNamePattern = regexp.MustCompile(`^[a-zA-Z0-9](-*[a-zA-Z0-9]){0,62}$`)

	// publicContentArn is the form of the ARN of a model in SageMaker's public hub. Its group is the model's name.
	publicContentArn = regexp.MustCompile(`^arn:[a-z0-9-.]{1,63}:sagemaker:\w+(?:-\w+)+:aws:hub-content/[a-zA-Z0-9](-*[a-zA-Z0-9]){0,62}/Model/([a-zA-Z0-9](-*[a-zA-Z0-9]){0,63})$`)

	// minVersionPattern is the form of a minimum version, such as 1.0.0.
	minVersionPattern = regexp.MustCompile(`^\d{1,4}\.\d{1,4}\.\d{1,4}$`)

	// versionSuffix is the version DescribeHubContent adds to the end of a hub content's ARN, such as /1.4.3.
	versionSuffix = regexp.MustCompile(`/\d{1,4}\.\d{1,4}\.\d{1,4}$`)
)

const (
	// hubNotFound is the code of a hub, hub content, or public model AWS doesn't have, and hubInUse the code AWS gives
	// a reference that already exists.
	hubNotFound = "ResourceNotFound"
	hubInUse    = "ResourceInUse"

	// hubTimeout is how long UCP waits for AWS to add or remove a reference. AWS documents no import time for a
	// reference, which points to the public model rather than copying it.
	hubTimeout = 15 * time.Minute

	// hubCreateVisibility is how long after CreateHubContentReference DescribeHubContent may still not show the
	// reference (native.Options.CreateVisibility). AWS doesn't document how soon SageMaker shows it, so this is a
	// margin, not a measurement.
	hubCreateVisibility = 30 * time.Second
)

// HubContentReference serves AWS::SageMaker::HubContentReference: a reference in a private SageMaker hub to a model in
// SageMaker's public JumpStart hub, made with CreateHubContentReference. Its identifier is HubName and HubContentName
// joined with "|". AWS can change only MinVersion and the tags, so every other property is create-only.
type HubContentReference struct {
	api HubAPI
}

// NewHubContentReference returns the handler for SageMaker hub content references.
func NewHubContentReference(api HubAPI) *HubContentReference {
	return &HubContentReference{api: api}
}

// TypeName returns AWS::SageMaker::HubContentReference.
func (h *HubContentReference) TypeName() string {
	return hubReferenceType
}

// Options returns how UCP uses the handler. AWS lists a hub's contents only per hub, which UCP has no list for, so the
// type can't be listed.
func (h *HubContentReference) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverByIdentifier,
		CreateTimeout:    hubTimeout,
		UpdateTimeout:    hubTimeout,
		DeleteTimeout:    hubTimeout,
		CreateVisibility: hubCreateVisibility,
	}
}

// invalidHubReference is the failure of a template value AWS wouldn't take. It names the property and what it must be,
// never the value.
func invalidHubReference(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, hubReferenceType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// hubReferenceChecks are the rules of the template's string values, so UCP rejects one AWS wouldn't take, such as "",
// before any AWS call.
var hubReferenceChecks = []struct {
	name  string
	want  string
	valid func(string) bool
}{
	// AWS also takes a hub's ARN, but one hub would then have two identifiers, so Radius takes only the name.
	{"HubName", "the name of a private hub: 1 to 63 letters, digits, and hyphens, starting and ending with a letter or digit", hubNamePattern.MatchString},
	{"SageMakerPublicHubContentArn", "the ARN of a model in SageMaker's public hub, such as arn:aws:sagemaker:us-west-2:aws:hub-content/SageMakerPublicHub/Model/<model>", func(s string) bool {
		return len(s) <= 255 && publicContentArn.MatchString(s)
	}},
	{"HubContentName", "1 to 63 letters, digits, and hyphens, starting and ending with a letter or digit", hubNamePattern.MatchString},
	{"MinVersion", "a version such as 1.0.0", minVersionPattern.MatchString},
}

// Validate rejects a template value AWS wouldn't take, such as "", before UCP saves anything.
func (h *HubContentReference) Validate(properties map[string]any) error {
	return checkHubReference(properties, false)
}

// checkHubReference rejects a value of properties AWS wouldn't take. An `existing` lookup takes "" as a value left out,
// so with skipEmpty it skips "".
func checkHubReference(properties map[string]any, skipEmpty bool) error {
	for _, check := range hubReferenceChecks {
		value, ok := properties[check.name]
		if !ok || value == nil {
			continue
		}
		s, ok := value.(string)
		switch {
		case ok && s == "" && skipEmpty:
		case ok && s == "":
			return awsapi.Empty(check.name, check.want)
		case !ok || !check.valid(s):
			return invalidHubReference(check.name, check.want)
		}
	}
	return nil
}

// contentName returns the name of the reference in its hub: HubContentName, or the public model's name when the
// template leaves it out. Radius always sends the name, so the identifier never depends on the name AWS would choose.
func contentName(properties map[string]any) string {
	if name := awsapi.String(properties, "HubContentName"); name != "" {
		return name
	}
	if parts := publicContentArn.FindStringSubmatch(awsapi.String(properties, "SageMakerPublicHubContentArn")); parts != nil {
		return parts[2]
	}
	return ""
}

// Identifier returns HubName and the reference's name joined with "|", or "" when the template doesn't give them. A
// public model whose name is longer than a reference's name can be needs HubContentName.
func (h *HubContentReference) Identifier(properties map[string]any) (string, error) {
	if err := checkHubReference(properties, true); err != nil {
		return "", err
	}
	hub, name := awsapi.String(properties, "HubName"), contentName(properties)
	if hub == "" || name == "" {
		return "", nil
	}
	if !hubNamePattern.MatchString(name) {
		return "", invalidHubReference("HubContentName", "set, because the public model's name is longer than a reference's name can be")
	}
	return hub + "|" + name, nil
}

// splitHubReference returns the hub and the reference's name of an identifier.
func splitHubReference(identifier string) (string, string, error) {
	hub, name, ok := strings.Cut(identifier, "|")
	if !ok || !hubNamePattern.MatchString(hub) || !hubNamePattern.MatchString(name) {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be HubName|HubContentName", identifier, hubReferenceType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return hub, name, nil
}

// describe returns the reference with the identifier, or ErrNotFound.
func (h *HubContentReference) describe(ctx context.Context, region string, identifier string) (*sagemaker.DescribeHubContentOutput, error) {
	hub, name, err := splitHubReference(identifier)
	if err != nil {
		return nil, err
	}
	out, err := h.api.DescribeHubContent(ctx, &sagemaker.DescribeHubContentInput{
		HubName:        aws.String(hub),
		HubContentName: aws.String(name),
		HubContentType: types.HubContentTypeModelReference,
	}, inRegion(region))
	if err != nil {
		// Progress returns this error too, so a throttle stays as the SDK returned it: the worker requeues it, where a
		// native.Failure would fail an operation AWS may have applied.
		return nil, awsapi.NotFound(err, hubNotFound)
	}
	return out, nil
}

// unversioned returns arn without the version DescribeHubContent adds to its end. CreateHubContentReference takes a
// public model's ARN only without it, and the tag calls take a reference's ARN only without it.
func unversioned(arn *string) string {
	return versionSuffix.ReplaceAllString(aws.ToString(arn), "")
}

// Read returns the reference's properties. AWS reports the ARNs with the version of the public model at their end,
// which Read leaves out, so they match the template and the tag calls take them.
func (h *HubContentReference) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	out, err := h.describe(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	arn := unversioned(out.HubContentArn)
	tags, err := h.tags(ctx, region, aws.String(arn))
	if err != nil {
		return nil, err
	}
	return awsapi.EncodeObject(map[string]any{
		"HubName":                      out.HubName,
		"HubContentName":               out.HubContentName,
		"SageMakerPublicHubContentArn": unversioned(out.SageMakerPublicHubContentArn),
		"MinVersion":                   out.ReferenceMinVersion,
		"HubArn":                       out.HubArn,
		"HubContentArn":                arn,
		"HubContentStatus":             out.HubContentStatus,
		"HubContentVersion":            out.HubContentVersion,
		"Tags":                         awsapi.TagListOf(tags),
	})
}

// tags returns the tags of the reference with the ARN.
func (h *HubContentReference) tags(ctx context.Context, region string, arn *string) ([]types.Tag, error) {
	tags := []types.Tag{}
	var token *string
	for {
		page, err := h.api.ListTags(ctx, &sagemaker.ListTagsInput{ResourceArn: arn, NextToken: token}, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, hubNotFound)
		}
		tags = append(tags, page.Tags...)
		if token = page.NextToken; token == nil {
			return tags, nil
		}
	}
}

// alreadyReferenced is the failure of a create AWS answers as a reference that already exists. UCP reads AWS by the
// identifier before it creates a reference, so it may be one an earlier attempt of this create made, such as one whose
// response was lost. The outcome is unknown, so UCP keeps the record and the next deploy finds it.
func alreadyReferenced(identifier string) error {
	return &native.Failure{
		Message: fmt.Sprintf("AWS already has the hub content reference %q, which an earlier attempt of this deploy may have made. Deploy again to manage it.", identifier),
		Outcome: native.OutcomeUnknown,
	}
}

// Create adds the reference to the hub, with the name Identifier gives.
func (h *HubContentReference) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if err := checkHubReference(request.Properties, request.FromRecord); err != nil {
		return "", err
	}
	identifier, err := h.Identifier(request.Properties)
	if err != nil {
		return "", err
	}
	if identifier == "" {
		return "", invalidHubReference("HubName and SageMakerPublicHubContentArn", "set")
	}
	hub, name, _ := strings.Cut(identifier, "|")
	input := &sagemaker.CreateHubContentReferenceInput{
		HubName:                      aws.String(hub),
		HubContentName:               aws.String(name),
		SageMakerPublicHubContentArn: aws.String(awsapi.String(request.Properties, "SageMakerPublicHubContentArn")),
		Tags:                         awsapi.SDKTags[types.Tag](awsapi.Tags(request.Properties)),
	}
	if v := awsapi.String(request.Properties, "MinVersion"); v != "" {
		input.MinVersion = aws.String(v)
	}
	_, err = h.api.CreateHubContentReference(ctx, input, inRegion(request.Region()))
	switch {
	case err == nil:
		return identifier, nil
	case awsapi.HasCode(err, hubInUse) && !awsapi.Retried(err):
		return identifier, alreadyReferenced(identifier)
	}
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	// AWS may have made the reference when it didn't reject the call, such as when the response was lost.
	return identifier, err
}

// Update changes MinVersion and the tags. AWS has no call that removes MinVersion, so a template that leaves it out
// after one that set it is rejected before any call.
func (h *HubContentReference) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	changed := awsapi.Changed(request)
	setMin := slices.Contains(changed, "MinVersion")
	if setMin && awsapi.String(request.Desired, "MinVersion") == "" {
		return invalidHubReference("MinVersion", "set once it has been set, because AWS has no call that removes it. Set it to 1.0.0 to allow every version")
	}
	hub, name, err := splitHubReference(request.Identifier)
	if err != nil {
		return err
	}
	var calls []func() error
	if setMin {
		calls = append(calls, func() error {
			_, err := h.api.UpdateHubContentReference(ctx, &sagemaker.UpdateHubContentReferenceInput{
				HubName:        aws.String(hub),
				HubContentName: aws.String(name),
				HubContentType: types.HubContentTypeModelReference,
				MinVersion:     aws.String(awsapi.String(request.Desired, "MinVersion")),
			}, inRegion(request.Region()))
			return err
		})
	}
	var set []awsapi.Tag
	var remove []string
	if slices.Contains(changed, "Tags") {
		set, remove = awsapi.TagChanges(awsapi.Tags(request.Current), awsapi.Tags(request.Desired))
	}
	arn := aws.String(awsapi.String(request.Current, "HubContentArn"))
	if len(remove) > 0 {
		calls = append(calls, func() error {
			_, err := h.api.DeleteTags(ctx, &sagemaker.DeleteTagsInput{ResourceArn: arn, TagKeys: remove}, inRegion(request.Region()))
			return err
		})
	}
	if len(set) > 0 {
		calls = append(calls, func() error {
			_, err := h.api.AddTags(ctx, &sagemaker.AddTagsInput{ResourceArn: arn, Tags: awsapi.SDKTags[types.Tag](set)}, inRegion(request.Region()))
			return err
		})
	}
	return awsapi.Rejected(awsapi.Calls(calls...))
}

// Delete removes the reference from its hub. The public model stays as it is.
func (h *HubContentReference) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	region := native.Region(scope)
	hub, name, err := splitHubReference(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DeleteHubContentReference(ctx, &sagemaker.DeleteHubContentReferenceInput{
		HubName:        aws.String(hub),
		HubContentName: aws.String(name),
		HubContentType: types.HubContentTypeModelReference,
	}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, hubNotFound))
}

// List is not supported: AWS lists a hub's contents only per hub (see Options). UCP calls it only for types it can
// list in a region.
func (h *HubContentReference) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", hubReferenceType)
}

// Progress reads the reference's status. A create is done once AWS shows it available, and a delete once AWS no
// longer has it.
func (h *HubContentReference) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	region := native.Region(scope)
	out, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	status := string(out.HubContentStatus)
	switch {
	case op == native.OperationDelete && out.HubContentStatus == types.HubContentStatusDeleteFailed:
		return native.Progress{Done: true, State: status, Failure: &native.Failure{
			Message: fmt.Sprintf("SageMaker couldn't remove the hub content reference %q: %s", identifier, aws.ToString(out.FailureReason)),
			Outcome: native.OutcomeUnknown,
		}}, nil
	case op == native.OperationDelete:
		return native.Progress{State: status, Waiting: "deleted"}, nil
	case out.HubContentStatus == types.HubContentStatusImportFailed:
		return native.Progress{Done: true, State: status, Failure: &native.Failure{
			Message: fmt.Sprintf("SageMaker couldn't add the hub content reference %q: %s. Delete it, then deploy again.", identifier, aws.ToString(out.FailureReason)),
			Outcome: native.OutcomeUnknown,
		}}, nil
	case out.HubContentStatus == types.HubContentStatusAvailable:
		return native.Progress{Done: true, State: status}, nil
	}
	return native.Progress{State: status, Waiting: string(types.HubContentStatusAvailable)}, nil
}
