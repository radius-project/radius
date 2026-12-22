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

package lakeformation

import (
	"context"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const (
	resourceType = "AWS::LakeFormation::Resource"

	// serviceLinkedRolePath is in the ARN of the service-linked role Lake Formation uses for a resource registered with
	// UseServiceLinkedRole, AWSServiceRoleForLakeFormationDataAccess.
	serviceLinkedRolePath = ":role/aws-service-role/lakeformation.amazonaws.com/"
)

var (
	_ native.Handler           = (*Resource)(nil)
	_ native.IdentifierEncoder = (*Resource)(nil)
)

// Resource serves AWS::LakeFormation::Resource, a data location registered with Lake Formation. Its identifier, Id,
// is ResourceArn.
//
// UseServiceLinkedRole is write-only, because AWS returns only the role, as RoleArn. AWS can't edit a location
// registered with the service-linked role, and only RegisterResource sets that role up, so an update that changes a
// location with the service-linked role, or turns it on, registers the location again. Every other change goes
// through UpdateResource.
type Resource struct {
	api API
}

// NewResource returns the handler for Lake Formation registered resources.
func NewResource(api API) *Resource {
	return &Resource{api: api}
}

// TypeName returns AWS::LakeFormation::Resource.
func (h *Resource) TypeName() string {
	return resourceType
}

// Options returns how UCP uses the handler.
func (h *Resource) Options() native.Options {
	return native.Options{
		// Cloud Control serves it in every region checked, and does what this handler does.
		Routing:  native.SwitchToCloudControl,
		List:     native.ListRegion,
		Recovery: native.RecoverByIdentifier,
	}
}

// Identifier returns ResourceArn.
func (h *Resource) Identifier(properties map[string]any) (string, error) {
	return awsapi.String(properties, "ResourceArn"), nil
}

func (h *Resource) describe(ctx context.Context, region string, identifier string) (*types.ResourceInfo, error) {
	out, err := h.api.DescribeResource(ctx, &lakeformation.DescribeResourceInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFoundCode)
	}
	if out.ResourceInfo == nil {
		return nil, native.ErrNotFound
	}
	return out.ResourceInfo, nil
}

// Read returns the registered resource's properties.
func (h *Resource) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	info, err := h.describe(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return resourceProperties(identifier, info), nil
}

// resourceProperties returns the properties of the registered location arn. DescribeResource doesn't return the ARN
// in ResourceInfo, so it comes from the identifier.
func resourceProperties(arn string, info *types.ResourceInfo) map[string]any {
	properties := map[string]any{"Id": arn, "ResourceArn": arn}
	if info.RoleArn != nil {
		properties["RoleArn"] = *info.RoleArn
	}
	if info.HybridAccessEnabled != nil {
		properties["HybridAccessEnabled"] = *info.HybridAccessEnabled
	}
	if info.WithFederation != nil {
		properties["WithFederation"] = *info.WithFederation
	}
	return properties
}

// isServiceLinkedRole reports whether the role ARN is Lake Formation's service-linked role.
func isServiceLinkedRole(roleArn string) bool {
	return strings.Contains(roleArn, serviceLinkedRolePath)
}

// emptyRole is the failure for a RoleArn set to "", which AWS can't take: it isn't an IAM role's ARN. Treating it as
// unset would keep the role AWS has, and the location would be registered again on every deploy.
func emptyRole() error {
	return awsapi.Empty("RoleArn", "set the ARN of an IAM role, or set UseServiceLinkedRole instead")
}

// Create registers the resource.
func (h *Resource) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if awsapi.SetsEmpty(request.Properties, "RoleArn") {
		return "", emptyRole()
	}
	if err := h.register(ctx, request.Region(), request.Properties); err != nil {
		return "", err
	}
	return h.Identifier(request.Properties)
}

func (h *Resource) register(ctx context.Context, region string, properties map[string]any) error {
	input := &lakeformation.RegisterResourceInput{}
	if err := awsapi.Decode(awsapi.Without(properties, "Id"), input); err != nil {
		return err
	}
	_, err := h.api.RegisterResource(ctx, input, inRegion(region))
	return err
}

// updatable are the properties UpdateResource changes.
var updatable = []string{"RoleArn", "HybridAccessEnabled", "WithFederation"}

// Update changes the role, HybridAccessEnabled, and WithFederation. A boolean the template removed goes back to
// false, and a template that leaves out RoleArn and UseServiceLinkedRole keeps the role AWS has.
//
// When the location has the service-linked role, or the template turns it on, Update deregisters the location and
// registers it again with the template's values, because AWS can't edit such a location. The template must then give
// a role, unless it keeps the service-linked role, and that is checked before any call. When registering fails after
// the location was deregistered, the failure is partly applied, and the next deploy registers it again, because the
// location is gone. Otherwise Update calls UpdateResource.
func (h *Resource) Update(ctx context.Context, request native.UpdateRequest) error {
	info, err := h.describe(ctx, request.Region(), request.Identifier)
	if err != nil {
		return err
	}
	changed := awsapi.Changed(request)
	if !slices.ContainsFunc(changed, func(name string) bool { return slices.Contains(updatable, name) || name == "UseServiceLinkedRole" }) {
		return nil
	}
	if awsapi.SetsEmpty(request.Desired, "RoleArn") && slices.Contains(changed, "RoleArn") {
		return emptyRole()
	}
	current := aws.ToString(info.RoleArn)
	useServiceLinkedRole, _ := request.Desired["UseServiceLinkedRole"].(bool)
	role := awsapi.String(request.Desired, "RoleArn")
	if !useServiceLinkedRole && role == "" {
		// The template leaves the role out, so the location keeps the one AWS has.
		useServiceLinkedRole, role = isServiceLinkedRole(current), current
	}
	hybrid, _ := request.Desired["HybridAccessEnabled"].(bool)
	federation, _ := request.Desired["WithFederation"].(bool)

	if !isServiceLinkedRole(current) && !useServiceLinkedRole {
		if !slices.ContainsFunc(changed, func(name string) bool { return slices.Contains(updatable, name) }) {
			return nil
		}
		input := &lakeformation.UpdateResourceInput{ResourceArn: aws.String(request.Identifier), RoleArn: aws.String(role)}
		if slices.Contains(changed, "HybridAccessEnabled") {
			input.HybridAccessEnabled = aws.Bool(hybrid)
		}
		if slices.Contains(changed, "WithFederation") {
			input.WithFederation = aws.Bool(federation)
		}
		_, err = h.api.UpdateResource(ctx, input, inRegion(request.Region()))
		return err
	}

	if useServiceLinkedRole && isServiceLinkedRole(current) && hybrid == aws.ToBool(info.HybridAccessEnabled) && federation == aws.ToBool(info.WithFederation) {
		// The location already has the template's values, such as when the template only adds RoleArn next to the
		// service-linked role, which AWS ignores.
		return nil
	}
	input := &lakeformation.RegisterResourceInput{
		ResourceArn:         aws.String(request.Identifier),
		HybridAccessEnabled: aws.Bool(hybrid),
		WithFederation:      aws.Bool(federation),
	}
	if useServiceLinkedRole {
		input.UseServiceLinkedRole = aws.Bool(true)
	}
	if role != "" && !isServiceLinkedRole(role) {
		// As a create does, RoleArn is sent when the template gives it, next to the service-linked role too.
		input.RoleArn = aws.String(role)
	}
	return awsapi.Calls(
		func() error {
			_, err := h.api.DeregisterResource(ctx, &lakeformation.DeregisterResourceInput{ResourceArn: aws.String(request.Identifier)}, inRegion(request.Region()))
			return err
		},
		func() error {
			_, err := h.api.RegisterResource(ctx, input, inRegion(request.Region()))
			return err
		},
	)
}

// Delete deregisters the resource.
func (h *Resource) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	region := native.Region(scope)
	_, err := h.api.DeregisterResource(ctx, &lakeformation.DeregisterResourceInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	return awsapi.NotFound(err, notFoundCode)
}

// List returns every resource registered with Lake Formation in the region.
func (h *Resource) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	region := native.Region(scope)
	out := []native.Resource{}
	var token *string
	for {
		page, err := h.api.ListResources(ctx, &lakeformation.ListResourcesInput{NextToken: token}, inRegion(region))
		if err != nil {
			return nil, err
		}
		for i := range page.ResourceInfoList {
			info := &page.ResourceInfoList[i]
			out = append(out, native.Resource{Identifier: aws.ToString(info.ResourceArn), Properties: resourceProperties(aws.ToString(info.ResourceArn), info)})
		}
		if token = page.NextToken; token == nil {
			return out, nil
		}
	}
}

// Progress reports every operation as finished, because registering, updating, and deregistering take effect at once.
func (h *Resource) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	return native.Progress{Done: true}, nil
}
