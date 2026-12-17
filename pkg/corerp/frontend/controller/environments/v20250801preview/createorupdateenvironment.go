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

package v20250801preview

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/corerp/datamodel/converter"
	"github.com/radius-project/radius/pkg/corerp/frontend/controller/util"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ ctrl.Controller = (*CreateOrUpdateEnvironmentv20250801preview)(nil)

// CreateOrUpdateEnvironmentv20250801preview is the controller implementation to create or update Radius.Core/environments resource.
type CreateOrUpdateEnvironmentv20250801preview struct {
	ctrl.Operation[*datamodel.Environment_v20250801preview, datamodel.Environment_v20250801preview]
}

// NewCreateOrUpdateEnvironmentv20250801preview creates a new controller for creating or updating a Radius.Core/environments resource.
func NewCreateOrUpdateEnvironmentv20250801preview(opts ctrl.Options) (ctrl.Controller, error) {
	return &CreateOrUpdateEnvironmentv20250801preview{
		ctrl.NewOperation(opts,
			ctrl.ResourceOptions[datamodel.Environment_v20250801preview]{
				RequestConverter:  converter.Environment20250801DataModelFromVersioned,
				ResponseConverter: converter.Environment20250801DataModelToVersioned,
			},
		),
	}, nil
}

// Run creates or updates a Radius.Core/environments resource.
func (e *CreateOrUpdateEnvironmentv20250801preview) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)
	newResource, err := e.GetResourceFromRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	old, etag, err := e.GetResource(ctx, serviceCtx.ResourceID)
	if err != nil {
		return nil, err
	}

	if resp, err := e.PrepareResource(ctx, req, newResource, old, etag); resp != nil || err != nil {
		return resp, err
	}

	// References are validated before the namespace is ensured, so a request
	// they reject leaves no namespace behind.
	//
	// Resolve recipe pack references (names or full IDs) to canonical resource IDs and
	// validate them, then persist the normalized IDs so downstream readers always see
	// fully-qualified references.
	normalizedRecipePacks, resp, err := e.resolveAndValidateRecipePacks(ctx, serviceCtx.ResourceID, newResource.Properties.RecipePacks)
	if resp != nil || err != nil {
		return resp, err
	}
	newResource.Properties.RecipePacks = normalizedRecipePacks

	// Validate referenced config resources exist and are of the correct type.
	if newResource.Properties.TerraformSettings != "" {
		if resp := validateConfigRef(ctx, e, newResource.Properties.TerraformSettings, datamodel.TerraformSettingsResourceType, "terraformSettings"); resp != nil {
			return resp, nil
		}
	}
	if newResource.Properties.BicepSettings != "" {
		if resp := validateConfigRef(ctx, e, newResource.Properties.BicepSettings, datamodel.BicepSettingsResourceType, "bicepSettings"); resp != nil {
			return resp, nil
		}
	}

	// The namespace to add Pod Security labels to after validation, and the client for its cluster.
	var podSecurityNamespace *corev1.Namespace
	var podSecurityClient client.Client
	authorization := e.Options().Authorization

	// Create Query filter to query kubernetes namespace used by the other environment resources.
	if newResource.Properties.Providers != nil && newResource.Properties.Providers.Kubernetes != nil {
		namespace := newResource.Properties.Providers.Kubernetes.Namespace

		// Default to the deployment-target cluster's namespace when the environment
		// does not specify one. In multi-cluster mode this is the namespace pinned by
		// the injected target kubeconfig (falling back to "default"); in single-cluster
		// mode it is "default". Persisting it here ensures recipes deploy into a real
		// namespace rather than the empty string.
		if namespace == "" {
			namespace = kubeutil.TargetClusterDefaultNamespace()
			// In enforce the frontend holds no target kubeconfig, so UCP, which does, resolves it.
			if ensurer := e.Options().Namespaces; ensurer != nil {
				resolved, err := ensurer.EnsureKubernetesNamespace(ctx, credentialbroker.KubernetesNamespaceRequest{
					Environment: serviceCtx.ResourceID.String(), ResolveDefault: true,
				})
				if err != nil {
					return nil, fmt.Errorf("resolve the deployment target's default namespace through UCP: %w", err)
				}
				namespace = resolved.Namespace
			}
			newResource.Properties.Providers.Kubernetes.Namespace = namespace
		}

		// Validate the namespace exists on the cluster the application's resources
		// will deploy to. In multi-cluster mode that is the external cluster named by
		// RADIUS_TARGET_KUBECONFIG, not the control-plane cluster Radius runs on, so
		// the check must run against the deployment-target cluster. In enforce UCP checks it
		// and adds the missing Pod Security labels there, because the frontend holds no target
		// kubeconfig.
		if ensurer := e.Options().Namespaces; ensurer != nil {
			// UCP applies the control-plane-namespace rule on the deployment target.
			ucpAuthorization := authorization
			ucpAuthorization.TargetClusterIsDistinct = true
			if resp, err := e.validateNamespace(ctx, serviceCtx, namespace, old, ucpAuthorization); resp != nil || err != nil {
				return resp, err
			}
			// As on the frontend's own path, the namespace must already exist. UCP never creates it
			// and never binds the environment's template identity there: an administrator creates
			// the namespace and its radius-template RoleBinding first. UCP still refuses protected,
			// control-plane and claimed namespaces.
			ensured, err := util.EnsureNamespaceThroughUCP(ctx, ensurer, credentialbroker.KubernetesNamespaceRequest{
				Environment: serviceCtx.ResourceID.String(), Namespace: namespace, RequireTemplateBinding: true,
				PodSecurityLevel: string(authorization.EffectivePodSecurityLevel()),
			}, serviceCtx.ResourceID.Type()+"/write", serviceCtx.ResourceID.String())
			if err != nil {
				return nil, err
			}
			if ensured.UID == "" {
				return rest.NewBadRequestResponse(namespaceMissingMessage(namespace)), nil
			}
			if ensured.TemplateUnbound {
				return rest.NewBadRequestResponse(templateBindingMissingMessage(namespace, ensured.TemplateServiceAccount)), nil
			}
			previousUID := ""
			if old != nil && old.Properties.Providers != nil && old.Properties.Providers.Kubernetes != nil {
				previousUID = old.Properties.Providers.Kubernetes.NamespaceUID
			}
			newResource.Properties.Providers.Kubernetes.NamespaceUID = util.OwnedNamespaceUID(ensured.Created, ensured.UID, previousUID)
		} else {
			namespaceClient, err := kubeutil.DeploymentTargetRuntimeClient(e.Options().KubeClient)
			if err != nil {
				return nil, err
			}
			authorization, err = kubeutil.DeploymentTargetAuthorization(ctx, authorization, e.Options().KubeClient, namespaceClient, serviceCtx.ResourceID.Type()+"/write", serviceCtx.ResourceID.String(), namespace)
			if err != nil {
				return nil, err
			}
			if resp, err := e.validateNamespace(ctx, serviceCtx, namespace, old, authorization); resp != nil || err != nil {
				return resp, err
			}

			ns := &corev1.Namespace{}
			err = namespaceClient.Get(ctx, client.ObjectKey{Name: namespace}, ns)
			if err != nil {
				if apierrors.IsNotFound(err) {
					return rest.NewBadRequestResponse(namespaceMissingMessage(namespace)), nil
				}
				return nil, err
			}
			if authorization.PodSecurityLabels(namespace) != nil {
				podSecurityNamespace, podSecurityClient = ns, namespaceClient
			}
		}
	} else if old != nil {
		// The environment is dropping its Kubernetes provider entirely. That releases a namespace
		// claim, which is not permitted once one has been established -- see validateNamespace.
		if existing := existingNamespace(old); existing != "" {
			return rest.NewBadRequestResponseWithCode(v1.CodeNamespaceImmutable, util.NamespaceImmutableMessage(existing, "")), nil
		}
	}

	// Radius.Core environments use a namespace the user created, so Radius adds only the Pod Security
	// labels that are not already set and never changes labels an operator set.
	if podSecurityNamespace != nil {
		added, err := kubeutil.AddPodSecurityLabels(ctx, podSecurityClient, podSecurityNamespace, authorization, serviceCtx.ResourceID.Type()+"/write", serviceCtx.ResourceID.String())
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			ucplog.FromContextOrDiscard(ctx).Info("Added Pod Security labels to the namespace", "namespace", podSecurityNamespace.Name, "labels", added)
		}
	}

	newResource.SetProvisioningState(v1.ProvisioningStateSucceeded)
	newEtag, err := e.SaveResource(ctx, serviceCtx.ResourceID.String(), newResource, etag)
	if err != nil {
		return nil, err
	}

	return e.ConstructSyncResponse(ctx, req.Method, newEtag, newResource)
}

func namespaceMissingMessage(namespace string) string {
	return fmt.Sprintf("Namespace '%s' does not exist in the Kubernetes cluster. Please create it before proceeding.", namespace)
}

func templateBindingMissingMessage(namespace, serviceAccount string) string {
	return fmt.Sprintf("Namespace '%s' has no RoleBinding that grants ClusterRole 'radius-template' to service account '%s'. "+
		"Please create it before proceeding.", namespace, serviceAccount)
}

// resolveAndValidateRecipePacks resolves each recipe pack reference to a canonical
// Radius.Core/recipePacks resource ID, verifies the referenced pack exists, and ensures
// that no two packs define a recipe for the same resource type.
//
// A reference may be either a full resource ID or a bare name (e.g. "postgresPack"). A
// bare name is resolved against the environment's own plane and resource group, so
// authors can link a previously deployed pack without repeating the full path. The
// returned slice contains the canonical full resource IDs to persist.
func (e *CreateOrUpdateEnvironmentv20250801preview) resolveAndValidateRecipePacks(ctx context.Context, envID resources.ID, recipePacks []string) ([]string, rest.Response, error) {
	if len(recipePacks) == 0 {
		return recipePacks, nil, nil
	}

	resolved := make([]string, 0, len(recipePacks))
	// resourceTypeMap stores map[lowercaseResourceType]recipePackID to detect conflicts
	// where two packs register a recipe for the same resource type.
	resourceTypeMap := make(map[string]string)

	for _, ref := range recipePacks {
		packID, resp := resolveRecipePackRef(envID, ref)
		if resp != nil {
			return nil, resp, nil
		}

		// Fail fast if the referenced recipe pack does not exist in the resolved scope.
		obj, err := e.DatabaseClient().Get(ctx, packID)
		if err != nil {
			if !errors.Is(err, &database.ErrNotFound{}) {
				return nil, nil, err
			}
			return nil, rest.NewBadRequestResponse(fmt.Sprintf("Referenced recipe pack %q could not be found (resolved to %q): %v", ref, packID, err)), nil
		}

		recipePack := &datamodel.RecipePack{}
		if err := obj.As(recipePack); err != nil {
			return nil, rest.NewBadRequestResponse(fmt.Sprintf("Failed to parse recipe pack %q: %v", packID, err)), nil
		}

		// Check for conflicting resource types across recipe packs.
		for resourceType := range recipePack.Properties.Recipes {
			resourceTypeKey := strings.ToLower(resourceType)
			if existingPackID, exists := resourceTypeMap[resourceTypeKey]; exists {
				if !strings.EqualFold(existingPackID, packID) {
					return nil, rest.NewConflictResponse(fmt.Sprintf("Resource type '%s' is defined in multiple recipe packs: %s and %s", resourceType, existingPackID, packID)), nil
				}
				continue
			}
			resourceTypeMap[resourceTypeKey] = packID
		}

		resolved = append(resolved, packID)
	}

	return resolved, nil, nil
}

// resolveRecipePackRef converts a single recipe pack reference into a canonical
// Radius.Core/recipePacks resource ID. A full resource ID is validated to be of the
// recipe pack type; a bare name is resolved against the environment's plane and resource
// group (envID.RootScope()). It returns a populated rest.Response on validation failure.
func resolveRecipePackRef(envID resources.ID, ref string) (string, rest.Response) {
	// A full resource ID parses successfully; validate it points at a recipe pack.
	if id, err := resources.ParseResource(ref); err == nil {
		if !strings.EqualFold(id.Type(), datamodel.RecipePackResourceType) {
			return "", rest.NewBadRequestResponse(fmt.Sprintf("Referenced recipe pack %q has type %q; expected %q.", ref, id.Type(), datamodel.RecipePackResourceType))
		}
		return id.String(), nil
	}

	// Otherwise treat the reference as a bare name scoped to the environment.
	if ref == "" || strings.Contains(ref, resources.SegmentSeparator) {
		return "", rest.NewBadRequestResponse(fmt.Sprintf("Invalid recipe pack reference %q: provide a recipe pack name or a %s resource ID.", ref, datamodel.RecipePackResourceType))
	}

	scopeID, err := resources.ParseScope(envID.RootScope())
	if err != nil {
		return "", rest.NewBadRequestResponse(fmt.Sprintf("Could not resolve recipe pack %q within scope %q.", ref, envID.RootScope()))
	}

	packID := scopeID.Append(resources.TypeSegment{Type: datamodel.RecipePackResourceType, Name: ref})
	// Re-parse to reject structurally invalid names (e.g. empty or containing '/').
	if _, err := resources.ParseResource(packID.String()); err != nil {
		return "", rest.NewBadRequestResponse(fmt.Sprintf("Invalid recipe pack reference %q: provide a recipe pack name or a %s resource ID.", ref, datamodel.RecipePackResourceType))
	}

	return packID.String(), nil
}

// validateConfigRef checks that the referenced resource ID parses, has the
// expected resource type, and exists. It returns a populated rest.Response on
// validation failure or nil on success. propertyName is the user-facing field
// label used in error messages (e.g. "terraformSettings").
//
// Without the type check, any existing resource ID (a recipe pack, an
// application, etc.) would silently pass and the loader would fail at recipe
// execution time with a confusing error.
func validateConfigRef(
	ctx context.Context,
	e *CreateOrUpdateEnvironmentv20250801preview,
	resourceID string,
	expectedType string,
	propertyName string,
) rest.Response {
	id, parseErr := resources.Parse(resourceID)
	if parseErr != nil {
		return rest.NewBadRequestResponse(fmt.Sprintf("Invalid %s resource ID: %s", propertyName, resourceID))
	}
	if !strings.EqualFold(id.Type(), expectedType) {
		return rest.NewBadRequestResponse(fmt.Sprintf("Referenced %s resource %q has type %q; expected %q.", propertyName, resourceID, id.Type(), expectedType))
	}
	// Operation.GetResource clears the error and returns a nil resource on
	// not-found, so check both. err covers transport/decode failures; the
	// nil out covers the resource-missing case.
	out, _, err := e.GetResource(ctx, id)
	if err != nil {
		return rest.NewInternalServerErrorARMResponse(v1.ErrorResponse{
			Error: &v1.ErrorDetails{
				Code:    v1.CodeInternal,
				Message: fmt.Sprintf("Failed to look up referenced %s resource %q: %s", propertyName, resourceID, err.Error()),
			},
		})
	}
	if out == nil {
		return rest.NewBadRequestResponse(fmt.Sprintf("Referenced %s resource %q does not exist.", propertyName, resourceID))
	}
	return nil
}

// existingNamespace returns the Kubernetes namespace recorded on a stored environment, or the
// empty string when the environment has no Kubernetes provider.
func existingNamespace(old *datamodel.Environment_v20250801preview) string {
	if old == nil || old.Properties.Providers == nil || old.Properties.Providers.Kubernetes == nil {
		return ""
	}

	return old.Properties.Providers.Kubernetes.Namespace
}

// validateNamespace enforces the namespace rules for Radius.Core/environments. It returns a
// non-nil response when the request must be rejected.
//
// The rules differ between create and update, which is what keeps the constraint from disrupting
// unrelated writes:
//
//   - Create, or an update that claims a namespace for the first time: the namespace must not
//     already be claimed by another environment anywhere in the plane.
//   - Update where a namespace is already established: the namespace is immutable. Changing it
//     would orphan everything already deployed into the old namespace, and clearing it would
//     release a claim that other environments were validated against.
//
// Because the namespace cannot change once set, an update that leaves it alone cannot introduce a
// conflict and therefore skips the uniqueness query entirely. That is deliberate: writes that
// merely touch other properties -- registering a recipe, syncing recipe pack references -- must not
// fail because of a namespace the caller never intended to modify.
func (e *CreateOrUpdateEnvironmentv20250801preview) validateNamespace(
	ctx context.Context,
	serviceCtx *v1.ARMRequestContext,
	namespace string,
	old *datamodel.Environment_v20250801preview,
	authorization authz.Options,
) (rest.Response, error) {
	// Runs before the namespace checks below so that an environment already pinned to the
	// control-plane namespace is also rejected on update.
	if err := authorization.AdmitNamespace(ctx, serviceCtx.ResourceID.Type()+"/write", serviceCtx.ResourceID.String(), namespace); err != nil {
		return nil, err
	}

	if existing := existingNamespace(old); existing != "" {
		if !strings.EqualFold(existing, namespace) {
			return rest.NewBadRequestResponseWithCode(v1.CodeNamespaceImmutable, util.NamespaceImmutableMessage(existing, namespace)), nil
		}

		return nil, nil
	}

	// A namespace is cluster-scoped, so two environments sharing one would deploy into the same
	// place and their recipe-created resources could collide. The search spans every resource
	// group in the plane and both environment resource types.
	conflictingID, err := util.FindEnvironmentNamespaceConflict(ctx, e.DatabaseClient(), serviceCtx.ResourceID.PlaneScope(), namespace, serviceCtx.ResourceID.String())
	if err != nil {
		return nil, err
	}

	if conflictingID != "" {
		return rest.NewConflictResponseWithCode(v1.CodeNamespaceAlreadyInUse, util.NamespaceConflictMessage(namespace, conflictingID)), nil
	}

	return nil, nil
}
