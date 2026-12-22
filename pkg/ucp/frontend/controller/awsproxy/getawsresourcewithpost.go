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
package awsproxy

import (
	"context"
	"encoding/json"
	"fmt"
	http "net/http"
	"strings"

	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/middleware"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	ucpaws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/servicecontext"
	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/ucplog"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"

	"github.com/radius-project/radius/pkg/retry"
)

var _ armrpc_controller.Controller = (*GetAWSResourceWithPost)(nil)

// GetAWSResourceWithPost is the controller implementation to get an AWS resource.
type GetAWSResourceWithPost struct {
	armrpc_controller.Operation[*datamodel.AWSResource, datamodel.AWSResource]
	awsClients ucpaws.Clients
	retryer    *retry.Retryer
}

// NewGetAWSResourceWithPost creates a new GetAWSResourceWithPost controller with the given options and AWS clients.
func NewGetAWSResourceWithPost(opts armrpc_controller.Options, awsClients ucpaws.Clients, retryer *retry.Retryer) (armrpc_controller.Controller, error) {
	return &GetAWSResourceWithPost{
		Operation:  armrpc_controller.NewOperation(opts, armrpc_controller.ResourceOptions[datamodel.AWSResource]{}),
		awsClients: awsClients,
		retryer:    retryer,
	}, nil
}

// Run reads an AWS resource that Radius may not have created, for a Bicep `existing` block that sets name or
// properties. It reads AWS by the top-level name in the body when it is set, and otherwise by the identifiers in the
// properties. It computes the resource ID and returns an OK response with the resource details. If the resource is not found,
// it returns a NotFound response. If any other error occurs, it returns an error response.
func (p *GetAWSResourceWithPost) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (armrpc_rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	serviceCtx := servicecontext.AWSRequestContextFromContext(ctx)
	scope, errResponse := readScopeFromRequest(req.URL.Path, p.Options().PathBase)
	if errResponse != nil {
		return errResponse, nil
	}
	region := native.Region(scope)
	if errResponse := unsupportedTypeResponse(serviceCtx.ResourceTypeInAWSFormat()); errResponse != nil {
		return errResponse, nil
	}

	body, err := readRequestBody(req)
	if err != nil {
		return badRequest(err.Error()), nil
	}
	name, errResponse := body.nameString()
	if errResponse != nil {
		return errResponse, nil
	}

	rt, err := routeType(ctx, p.awsClients, serviceCtx.ResourceTypeInAWSFormat(), region)
	if err != nil {
		return ucpaws.HandleAWSError(ctx, err)
	}
	// A recipe reads an output resource again by the ID UCP returned for it. Only that ID's last segment is decoded:
	// a top-level name is the AWS identifier itself, even when it looks escaped, as on PUT.
	if id := req.Header.Get(sdkclients.AWSResourceIDHeader); id != "" {
		if name, errResponse = identifierOfID(serviceCtx.ResourceID, id); errResponse != nil {
			return errResponse, nil
		}
	}
	describeTypeOutput := rt.typeInfo
	if describeTypeOutput == nil {
		describeTypeOutput, err = describeType(ctx, p.awsClients, serviceCtx.ResourceTypeInAWSFormat(), region)
		if err != nil {
			return ucpaws.HandleAWSError(ctx, err)
		}
	}

	if describeTypeOutput == nil || describeTypeOutput.Schema == nil {
		return nil, fmt.Errorf("CloudFormation DescribeType returned no schema for %s", serviceCtx.ResourceTypeInAWSFormat())
	}
	// A top-level name is the AWS primary identifier of the resource. Otherwise the identifier comes from the
	// properties: as a native handler declares it, with either handler, so `existing` finds the resource by the same
	// identifier as create and take-over. Without one, Cloud Control uses the primary identifier, or an additional
	// identifier that AWS resolves to the primary one. A native handler reads only by its identifier.
	awsResourceIdentifier := name
	var response *cloudcontrol.GetResourceOutput
	if awsResourceIdentifier == "" && (rt.handler != nil || hasEncoder(rt.native)) {
		awsResourceIdentifier, err = identifierFor(rt.native, body.Properties, *describeTypeOutput.Schema)
		if err != nil {
			return identifierError(ctx, &request{id: serviceCtx.ResourceID}, err)
		}
		if awsResourceIdentifier == "" && rt.handler != nil && hasEncoder(rt.native) && !rt.native.HandWritten {
			// The properties may give the primary identifier instead, such as the Id an earlier read returned, which
			// Cloud Control reads by where it serves the type. A native handler returns its identifier there too.
			awsResourceIdentifier, err = primaryIdentifierOf(body.Properties, *describeTypeOutput.Schema)
			if err != nil {
				return badRequest(err.Error()), nil
			}
		}
		if awsResourceIdentifier == "" && rt.handler != nil {
			return badRequest(fmt.Sprintf("Set the primary identifier properties of the AWS resource type %s to reference it with existing.", serviceCtx.ResourceTypeInAWSFormat())), nil
		}
	}
	if awsResourceIdentifier, err = resolveIdentifier(ctx, rt.native, scope, awsResourceIdentifier); err != nil {
		return handleError(ctx, serviceCtx.ResourceID, err)
	}
	if awsResourceIdentifier == "" {
		awsResourceIdentifier, response, errResponse, err = p.resolveReadIdentifier(ctx, body.Properties, *describeTypeOutput.Schema, serviceCtx.ResourceTypeInAWSFormat(), region)
		if err != nil || errResponse != nil {
			return errResponse, err
		}
	}

	cloudcontrolOpts := []func(*cloudcontrol.Options){CloudControlRegionOption(region)}
	logger.Info("Fetching resource", "resourceType", serviceCtx.ResourceTypeInAWSFormat(), "resourceID", awsResourceIdentifier)

	if response == nil {
		if err := p.retryer.RetryFunc(ctx, func(ctx context.Context) error {
			if rt.handler != nil {
				response, _, err = readNative(ctx, rt.handler, scope, awsResourceIdentifier, nil, nil)
				if err == nil && response == nil {
					err = native.ErrNotFound
				}
			} else {
				response, err = p.awsClients.CloudControl.GetResource(ctx, &cloudcontrol.GetResourceInput{
					TypeName:   new(serviceCtx.ResourceTypeInAWSFormat()),
					Identifier: aws.String(awsResourceIdentifier),
				}, cloudcontrolOpts...)
			}

			// If the resource is not found, retry.
			if isNotFound(err) {
				return retry.RetryableError(err)
			}

			// If any other error occurs, return the error.
			return err
		}); err != nil {
			if isNotFound(err) {
				return armrpc_rest.NewNotFoundMessageResponse(constructNotFoundResponseMessage(middleware.GetRelativePath(p.Options().PathBase, req.URL.Path), awsResourceIdentifier)), nil
			} else {
				return handleError(ctx, serviceCtx.ResourceID, err)
			}
		}
	}

	resourceProperties := map[string]any{}
	if response.ResourceDescription.Properties != nil {
		err := json.Unmarshal([]byte(*response.ResourceDescription.Properties), &resourceProperties)
		if err != nil {
			return nil, err
		}
	}
	if resp, err := addExtraProperties(ctx, p.awsClients.Kafka, serviceCtx.ResourceTypeInAWSFormat(), region, *describeTypeOutput.Schema, resourceProperties); resp != nil || err != nil {
		return resp, err
	}
	// AWS may return write-only values: a native schema can mark more properties write-only than CloudFormation's, and
	// some service APIs return secrets. Remove them last, so they are also removed from any extra property.
	writeOnly, err := writeOnlyPaths(*describeTypeOutput.Schema)
	if err != nil {
		return nil, err
	}
	propertypatch.RemovePaths(resourceProperties, writeOnly)

	// A type with a native handler gets one escaped segment. Cloud Control types keep the IDs they had before native
	// handlers, which other parts of Radius already store.
	segment := awsResourceIdentifier
	if rt.native != nil {
		segment = addressSegment(awsResourceIdentifier)
	}
	computedResourceID := computeResourceID(serviceCtx.ResourceID, segment)
	responseBody := map[string]any{
		"id":         computedResourceID,
		"name":       response.ResourceDescription.Identifier,
		"type":       serviceCtx.ResourceID.Type(),
		"properties": resourceProperties,
	}
	return armrpc_rest.NewOKResponse(responseBody), nil
}

func constructNotFoundResponseMessage(path string, resourceIDs string) string {
	path = strings.Split(path, "/:")[0]
	resourceIDs = strings.ReplaceAll(resourceIDs, "|", ", ")
	message := fmt.Sprintf("Resource %s with primary identifiers %s not found", path, resourceIDs)
	return message
}
