import "./common.tsp";
import "./ucp-operations.tsp";
import "../radius/v1/trackedresource.tsp";

using TypeSpec.Http;
using TypeSpec.Rest;
using Autorest;
using Azure.ResourceManager;
using OpenAPI;

namespace Ucp;

#suppress "@azure-tools/typespec-azure-resource-manager/arm-resource-path-segment-invalid-chars"
@doc("A GCP credential registered on a UCP plane.")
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

@doc("The parameter for the GCP plane name.")
model GcpPlaneNameParameter {
  @doc("The name of the GCP plane.")
  @path
  @segment("planes/gcp")
  @extension("x-ms-skip-url-encoding", true)
  @extension("x-ms-parameter-location", "method")
  planeName: ResourceNameString;
}

@doc("The GCP credential kind.")
enum GcpCredentialKind {
  @doc("Federated workload identity.")
  WorkloadIdentityFederation,

  @doc("A service account key.")
  ServiceAccountKey,
}

@doc("GCP credential metadata.")
@discriminator("kind")
model GcpCredentialProperties {
  @doc("The credential kind.")
  kind: GcpCredentialKind;
}

@doc("A federated workload identity credential.")
model GcpWorkloadIdentityFederationCredentialProperties
  extends GcpCredentialProperties {
  kind: GcpCredentialKind.WorkloadIdentityFederation;

  @doc("The external account credential configuration, encoded as JSON.")
  @secret
  @visibility(Lifecycle.Create, Lifecycle.Update)
  externalAccount: string;
}

@doc("A service account key credential.")
model GcpServiceAccountKeyCredentialProperties extends GcpCredentialProperties {
  kind: GcpCredentialKind.ServiceAccountKey;

  @doc("The service account key file, encoded as JSON.")
  @secret
  @visibility(Lifecycle.Create, Lifecycle.Update)
  serviceAccountKey: string;
}

alias GcpCredentialBaseParameters = CredentialBaseParameters<
  GcpCredentialResource,
  GcpPlaneNameParameter
>;

@armResourceOperations
interface GcpCredentials {
  @doc("Get GCP credential metadata.")
  get is UcpResourceRead<GcpCredentialResource, GcpCredentialBaseParameters>;

  @doc("Create or replace a GCP credential.")
  createOrUpdate is UcpResourceCreateOrUpdateSync<
    GcpCredentialResource,
    GcpCredentialBaseParameters
  >;

  @doc("Delete a GCP credential.")
  delete is UcpResourceDeleteSync<
    GcpCredentialResource,
    GcpCredentialBaseParameters
  >;
}
