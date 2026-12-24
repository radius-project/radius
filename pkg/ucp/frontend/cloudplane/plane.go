/*
Copyright 2026 The Radius Authors.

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

package cloudplane

import (
	"context"
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/cloudprovider/protocol"
	"github.com/radius-project/radius/pkg/ucp"
)

// PlaneResource is GET /planes/{cloud}/{planeName}: what the plane's plugin described, such as how a Terraform
// Recipe configures the cloud's Terraform provider.
type PlaneResource struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Type       string         `json:"type"`
	Properties protocol.Plane `json:"properties"`
}

// planeController serves GET of a cloud plane. Every plane name of the plane type is served by the same plugin.
type planeController struct {
	plane *ucp.CloudPlane
}

// Run returns the plane.
func (c *planeController) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (armrpc_rest.Response, error) {
	id := v1.ARMRequestContextFromContext(ctx).ResourceID
	return armrpc_rest.NewOKResponse(PlaneResource{ID: id.String(), Name: id.Name(), Type: PlaneResourceType, Properties: c.plane.Describe}), nil
}
