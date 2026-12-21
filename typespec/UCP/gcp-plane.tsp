import "./common.tsp";
import "./planes.tsp";
import "./ucp-operations.tsp";
import "../radius/v1/trackedresource.tsp";

using TypeSpec.Http;
using TypeSpec.Rest;
using Azure.ResourceManager;
using Azure.ResourceManager.Foundations;

namespace Ucp;

@doc("The GCP plane resource.")
model GcpPlaneResource is TrackedResourceRequired<
  GenericPlaneResourceProperties,
  "System.GCP/planes",
  "planes"
> {
  @doc("The plane name.")
  @segment("gcp")
  @path
  @key("planeName")
  name: ResourceNameString;
}

@route("/planes")
@armResourceOperations
interface GcpPlanes {
  @doc("List GCP planes.")
  @get
  @route("/gcp")
  @list
  @armResourceList(GcpPlaneResource)
  list(...ApiVersionParameter):
    | ArmResponse<ResourceListResult<GcpPlaneResource>>
    | ErrorResponse;

  @doc("Get a GCP plane by name.")
  get is UcpResourceRead<
    GcpPlaneResource,
    PlaneBaseParameters<GcpPlaneResource>
  >;
}
