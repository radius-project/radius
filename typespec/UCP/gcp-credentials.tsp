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
import "./common.tsp";
import "../radius/v1/trackedresource.tsp";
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

#suppress "@azure-tools/typespec-azure-resource-manager/arm-resource-path-segment-invalid-chars"
model GcpCredentialResource is TrackedResourceRequired<
  GcpCredentialProperties,
  "gcpCredentials"
> {
  @key("credentialName")
  @doc("The GCP credential name.")
  @path
  @segment("providers/System.GCP/credentials")
  name: ResourceNameString;
}

@doc("The parameter for GCP plane name")
model GcpPlaneNameParameter {
  @doc("The name of GCP plane")
  @path
  @segment("planes/gcp")
  @extension("x-ms-skip-url-encoding", true)
  @extension("x-ms-parameter-location", "method")
  planeName: ResourceNameString;
}

@doc("GCP credential kind")
enum GCPCredentialKind {
  @doc("GCP Workload Identity Federation. UCP exchanges a projected Kubernetes service account token for a Google access token. For more information, please see: https://cloud.google.com/iam/docs/workload-identity-federation")
  WorkloadIdentityFederation,

  @doc("GCP service account key. For more information, please see: https://cloud.google.com/iam/docs/keys-create-delete")
  ServiceAccountKey,
}

@discriminator("kind")
@doc("GCP Credential properties")
model GcpCredentialProperties {
  @doc("The GCP credential kind")
  kind: GCPCredentialKind;

  @doc("The status of the asynchronous operation.")
  @visibility(Lifecycle.Read)
  provisioningState?: ProvisioningState;
}

@doc("GCP credential properties for Workload Identity Federation")
model GcpWorkloadIdentityFederationCredentialProperties
  extends GcpCredentialProperties {
  @doc("Workload Identity Federation credential kind")
  kind: GCPCredentialKind.WorkloadIdentityFederation;

  @doc("The external_account credential configuration JSON. It holds no secret: it names the workload identity pool provider audience, the token URL, an optional service account to impersonate, and the file of the projected Kubernetes service account token.")
  credentialConfig: string;

  @doc("The storage properties")
  storage: CredentialStorageProperties;
}

@doc("GCP credential properties for a service account key")
model GcpServiceAccountKeyCredentialProperties extends GcpCredentialProperties {
  @doc("Service account key credential kind")
  kind: GCPCredentialKind.ServiceAccountKey;

  @doc("The service account key JSON")
  @secret
  serviceAccountKey: string;

  @doc("The storage properties")
  storage: CredentialStorageProperties;
}

alias GcpCredentialBaseParameter<TResource> = CredentialBaseParameters<
  TResource,
  GcpPlaneNameParameter
>;

@armResourceOperations
interface GcpCredentials {
  @doc("List GCP credentials")
  list is UcpResourceList<
    GcpCredentialResource,
    {
      ...ApiVersionParameter;
      ...GcpPlaneNameParameter;
    }
  >;

  @doc("Get a GCP credential")
  get is UcpResourceRead<
    GcpCredentialResource,
    GcpCredentialBaseParameter<GcpCredentialResource>
  >;

  @doc("Create or update a GCP credential")
  createOrUpdate is UcpResourceCreateOrUpdateSync<
    GcpCredentialResource,
    GcpCredentialBaseParameter<GcpCredentialResource>
  >;

  @doc("Update a GCP credential")
  @patch(#{ implicitOptionality: true })
  update is UcpCustomPatchSync<
    GcpCredentialResource,
    GcpCredentialBaseParameter<GcpCredentialResource>
  >;

  @doc("Delete a GCP credential")
  delete is UcpResourceDeleteSync<
    GcpCredentialResource,
    GcpCredentialBaseParameter<GcpCredentialResource>
  >;
}
