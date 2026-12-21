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

import "@typespec/rest";
import "@typespec/versioning";
import "@typespec/openapi";
import "@azure-tools/typespec-autorest";
import "@azure-tools/typespec-azure-core";
import "@azure-tools/typespec-azure-resource-manager";

import "../radius/v1/ucprootscope.tsp";
import "../radius/v1/resources.tsp";
import "../radius/v1/trackedresource.tsp";
import "./common.tsp";
import "./planes.tsp";
import "./ucp-operations.tsp";

using TypeSpec.Http;
using TypeSpec.Rest;
using TypeSpec.Versioning;
using Autorest;
using Azure.Core;
using Azure.ResourceManager;
using Azure.ResourceManager.Foundations;
using OpenAPI;

namespace Ucp;

@doc("The GCP plane resource")
model GcpPlaneResource is TrackedResourceRequired<
  GcpPlaneResourceProperties,
  "System.GCP/planes",
  "planes"
> {
  @doc("The plane name.")
  @segment("gcp")
  @path
  @key("planeName")
  name: ResourceNameString;
}

@doc("The Plane properties.")
model GcpPlaneResourceProperties {
  @doc("The status of the asynchronous operation.")
  @visibility(Lifecycle.Read)
  provisioningState?: ProvisioningState;
}

@route("/planes")
@armResourceOperations
interface GcpPlanes {
  @doc("List GCP planes")
  @get
  @route("/gcp")
  @list
  @armResourceList(GcpPlaneResource)
  list(...ApiVersionParameter):
    | ArmResponse<ResourceListResult<GcpPlaneResource>>
    | ErrorResponse;

  @doc("Get a plane by name")
  get is UcpResourceRead<
    GcpPlaneResource,
    PlaneBaseParameters<GcpPlaneResource>
  >;

  #suppress "@azure-tools/typespec-azure-core/invalid-final-state" "Preserve the AutoRest final-state-via so the TypeSpec Go emitter restores poller options (radius-project/radius#11425)."
  @doc("Create or update a plane")
  @Azure.Core.useFinalStateVia("azure-async-operation")
  createOrUpdate is UcpResourceCreateOrUpdateAsync<
    GcpPlaneResource,
    PlaneBaseParameters<GcpPlaneResource>
  >;

  #suppress "@azure-tools/typespec-azure-core/invalid-final-state" "Preserve the AutoRest final-state-via so the TypeSpec Go emitter restores poller options (radius-project/radius#11425)."
  @doc("Update a plane")
  @patch(#{ implicitOptionality: true })
  @Azure.Core.useFinalStateVia("location")
  update is UcpCustomPatchAsync<
    GcpPlaneResource,
    PlaneBaseParameters<GcpPlaneResource>
  >;

  #suppress "@azure-tools/typespec-azure-core/invalid-final-state" "Preserve the AutoRest final-state-via so the TypeSpec Go emitter restores poller options (radius-project/radius#11425)."
  @doc("Delete a plane")
  @Azure.Core.useFinalStateVia("location")
  delete is UcpResourceDeleteAsync<
    GcpPlaneResource,
    PlaneBaseParameters<GcpPlaneResource>
  >;
}
