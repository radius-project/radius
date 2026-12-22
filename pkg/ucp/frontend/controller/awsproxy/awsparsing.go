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
	"encoding/json"
	"fmt"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	awsclient "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// getPrimaryIdentifiersFromSchema returns the primaryIdentifier field from the
// provided AWS CloudFormation type schema
func getPrimaryIdentifiersFromSchema(schema string) ([]string, error) {
	schemaObject := map[string]any{}
	err := json.Unmarshal([]byte(schema), &schemaObject)
	if err != nil {
		return nil, err
	}

	primaryIdentifiersObject, exists := schemaObject["primaryIdentifier"]
	if !exists {
		return nil, fmt.Errorf("primaryIdentifier not found in schema")
	}

	primaryIdentifiers, ok := primaryIdentifiersObject.([]any)
	if !ok {
		return nil, fmt.Errorf("primaryIdentifier is not an array")
	}

	var primaryIdentifiersString []string
	for _, primaryIdentifier := range primaryIdentifiers {
		primaryIdentifiersString = append(primaryIdentifiersString, primaryIdentifier.(string))
	}

	return primaryIdentifiersString, nil
}

// getPrimaryIdentifierFromMultiIdentifiers returns the primary identifier for the resource
// when provided desired primary identifier values and the resource type schema
func getPrimaryIdentifierFromMultiIdentifiers(properties map[string]any, schema string) (string, error) {
	primaryIdentifiers, err := getPrimaryIdentifiersFromSchema(schema)
	if err != nil {
		return "", err
	}

	var resourceID string
	for _, primaryIdentifier := range primaryIdentifiers {
		// Primary identifier is of the form /properties/<property-name>
		propertyName, err := propertypatch.ParsePropertyName(primaryIdentifier)
		if err != nil {
			return "", err
		}

		if _, ok := properties[propertyName]; !ok {
			// Mandatory property is missing
			err := &awsclient.AWSMissingPropertyError{
				PropertyName: propertyName,
			}
			return "", err
		}
		value, ok := properties[propertyName].(string)
		if !ok {
			return "", &native.Failure{Message: fmt.Sprintf("identifier property %s must be a string", propertyName), ClientError: true}
		}
		resourceID += value + "|"
	}

	resourceID = strings.TrimSuffix(resourceID, "|")
	return resourceID, nil
}

func computeResourceID(id resources.ID, resourceID string) string {
	computedID := strings.Split(id.String(), "/:")[0] + resources.SegmentSeparator + resourceID
	return computedID
}

// Extract Region from  a URI like /apis/api.ucp.dev/v1alpha3/planes/aws/aws/accounts/817312594854/regions/us-west-2/providers/...
func readRegionFromRequest(path string, pathBase string) (string, armrpc_rest.Response) {
	scope, errResponse := readScopeFromRequest(path, pathBase)
	return native.Region(scope), errResponse
}

// readScopeFromRequest returns the scope of the resource ID a URI like readRegionFromRequest's names, which native
// handlers take. It fails as readRegionFromRequest does when the URI names no region.
func readScopeFromRequest(path string, pathBase string) (cloudresource.Scope, armrpc_rest.Response) {
	path = strings.TrimPrefix(path, pathBase)
	resourceID, err := resources.Parse(path)
	if err != nil {
		errResponse := v1.ErrorResponse{
			Error: &v1.ErrorDetails{
				Code:    v1.CodeInvalid,
				Message: "failed to read region from request path: invalid path",
			},
		}

		response := armrpc_rest.NewBadRequestARMResponse(errResponse)
		return cloudresource.Scope{}, response
	}
	scope := native.ScopeOf(resourceID)
	if native.Region(scope) == "" {
		errResponse := v1.ErrorResponse{
			Error: &v1.ErrorDetails{
				Code:    v1.CodeInvalid,
				Message: "failed to read region from request path: 'regions' not found",
			},
		}
		response := armrpc_rest.NewBadRequestARMResponse(errResponse)
		return cloudresource.Scope{}, response

	}
	return scope, nil
}
