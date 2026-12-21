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

package applications

import (
	"context"
	"fmt"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	cdm "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/corerp/frontend/controller/util"
	"github.com/radius-project/radius/pkg/kubernetes"
	"github.com/radius-project/radius/pkg/kubeutil"
	rp_kube "github.com/radius-project/radius/pkg/rp/kube"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Radius uses Kubernetes namespace by following rules:
// +-----------------+--------------------+-------------------------------+-------------------------------+
// | namespace       | namespace override | env-scoped resource namespace | app-scoped resource namespace |
// | in Environments | in Applications    |                               |                               |
// +-----------------+--------------------+-------------------------------+-------------------------------+
// | envNS           | UNDEFINED          | envNS                         | envNS-{appName}               |
// | envNS           | appNS              | envNS                         | appNS                         |
// +-----------------+--------------------+-------------------------------+-------------------------------+

// CreateAppScopedNamespace checks if a namespace already exists for the application and creates one if it doesn't,
// returning an error if a conflict is found.
func CreateAppScopedNamespace(ctx context.Context, newResource, oldResource *datamodel.Application, opt *controller.Options) (rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)

	serviceCtx := v1.ARMRequestContextFromContext(ctx)

	env, err := getEnvironment(ctx, newResource.Properties.Environment, opt.DatabaseClient)
	if err != nil {
		return nil, err
	}
	// We want to skip setting up a namespace for environments with non-Kubernetes compute
	if env.Properties.Compute.Kind != rpv1.KubernetesComputeKind {
		logger.Info("Skipping namespace creation for non-Kubernetes environment", "environment", newResource.Properties.Environment)
		return nil, nil
	}

	kubeNamespace := ""
	ext := datamodel.FindExtension(newResource.Properties.Extensions, datamodel.KubernetesNamespaceExtension)
	if ext != nil {
		// Override environment namespace.
		kubeNamespace = ext.KubernetesNamespace.Namespace
	} else {
		// Construct namespace using the namespace specified by environment resource.
		envNamespace, err := rp_kube.FindNamespaceByEnvID(ctx, opt.DatabaseClient, newResource.Properties.Environment)
		if err != nil {
			return rest.NewBadRequestResponse(fmt.Sprintf("Environment %s could not be constructed: %s",
				newResource.Properties.Environment, err.Error())), nil
		}

		namespace := fmt.Sprintf("%s-%s", envNamespace, serviceCtx.ResourceID.Name())
		if valid, msg := kubernetes.IsValidObjectName(namespace); !valid {
			return rest.NewBadRequestResponse(fmt.Sprintf("Application namespace '%s' could not be created: %s",
				namespace, msg)), nil
		}

		kubeNamespace = kubernetes.NormalizeResourceName(namespace)
	}

	envID, err := resources.ParseResource(newResource.Properties.Environment)
	if err != nil {
		return rest.NewBadRequestResponse(fmt.Sprintf("Environment %s for application %s could not be found", envID.Name(), serviceCtx.ResourceID.Name())), nil
	}

	// A namespace is cluster-scoped, so another environment or application in any resource
	// group of the plane must not claim it.
	conflict, err := util.FindEnvironmentNamespaceConflict(ctx, opt.DatabaseClient, envID.PlaneScope(), kubeNamespace, "")
	if err != nil {
		return nil, err
	}
	if conflict != "" {
		return rest.NewConflictResponse(fmt.Sprintf("Environment %s with the same namespace (%s) already exists", conflict, kubeNamespace)), nil
	}
	oldID := ""
	if oldResource != nil {
		oldID = oldResource.ID
	}
	conflict, err = util.FindApplicationNamespaceConflict(ctx, opt.DatabaseClient, envID.PlaneScope(), kubeNamespace, oldID)
	if err != nil {
		return nil, err
	}
	if conflict != "" {
		return rest.NewConflictResponse(fmt.Sprintf("Application %s with the same namespace (%s) already exists", conflict, kubeNamespace)), nil
	}

	if valid, msg := kubernetes.IsValidObjectName(kubeNamespace); !valid {
		return rest.NewBadRequestResponse(fmt.Sprintf("'%s' is an invalid namespace name: %s. Please specify a valid namespace using 'kubernetesNamespace' extension in '$.properties.extensions[*]'.", kubeNamespace, msg)), nil
	}

	var previousUID string
	if oldResource != nil {
		c := oldResource.Properties.Status.Compute
		if c != nil && c.Kind == rpv1.KubernetesComputeKind && c.KubernetesCompute.Namespace != kubeNamespace {
			return rest.NewBadRequestResponse(fmt.Sprintf("Updating an application's Kubernetes namespace from '%s' to '%s' requires the application to be deleted and redeployed. Please delete your application and try again.", c.KubernetesCompute.Namespace, kubeNamespace)), nil
		}
		if c != nil {
			previousUID = c.KubernetesCompute.NamespaceUID
		}
	}

	// TODO: Move it to backend controller - https://github.com/radius-project/radius/issues/4742
	uid, created, err := ensureApplicationNamespace(ctx, opt, serviceCtx.ResourceID.Type()+"/write", serviceCtx.ResourceID.String(), envID.String(), kubeNamespace)
	if err != nil {
		return nil, err
	}
	if created {
		logger.Info("Created the namespace", "namespace", kubeNamespace)
	} else {
		logger.Info("Using existing namespace", "namespace", kubeNamespace)
	}

	// Populate kubernetes namespace to internal metadata property for query indexing.
	newResource.Properties.Status.Compute = &rpv1.EnvironmentCompute{
		Kind:              rpv1.KubernetesComputeKind,
		KubernetesCompute: rpv1.KubernetesComputeProperties{Namespace: kubeNamespace, NamespaceUID: util.OwnedNamespaceUID(created, uid, previousUID)},
	}

	return nil, nil
}

// ensureApplicationNamespace creates the application namespace on the cluster the application's
// resources deploy to, adds its missing Pod Security labels, and returns its live UID and whether
// it was created. In enforce UCP does this on the deployment target, because the frontend holds no
// target kubeconfig. Otherwise the namespace is created with the frontend's own client, on the
// target cluster when RADIUS_TARGET_KUBECONFIG is set.
func ensureApplicationNamespace(ctx context.Context, opt *controller.Options, action, application, environment, namespace string) (string, bool, error) {
	if opt.Namespaces != nil {
		ensured, err := util.EnsureNamespaceThroughUCP(ctx, opt.Namespaces, credentialbroker.KubernetesNamespaceRequest{
			Environment: environment, Application: application, Namespace: namespace, Create: true,
			PodSecurityLevel: string(opt.Authorization.EffectivePodSecurityLevel()),
		}, action, application)
		if err != nil {
			return "", false, err
		}
		return ensured.UID, ensured.Created, nil
	}

	namespaceClient, err := kubeutil.DeploymentTargetRuntimeClient(opt.KubeClient)
	if err != nil {
		return "", false, err
	}
	authorization, err := kubeutil.DeploymentTargetAuthorization(ctx, opt.Authorization, opt.KubeClient, namespaceClient, action, application, namespace)
	if err != nil {
		return "", false, err
	}
	if err := authorization.AdmitNamespace(ctx, action, application, namespace); err != nil {
		return "", false, err
	}
	created, added, err := kubeutil.CreateNamespace(ctx, namespaceClient, namespace, authorization, action, application)
	if err != nil {
		return "", false, err
	}
	if len(added) > 0 {
		ucplog.FromContextOrDiscard(ctx).Info("Added Pod Security labels to the namespace", "namespace", namespace, "labels", added)
	}
	live := &corev1.Namespace{}
	if err := namespaceClient.Get(ctx, runtimeclient.ObjectKey{Name: namespace}, live); err != nil {
		return "", false, err
	}
	return string(live.UID), created, nil
}

// getEnvironment retrieves an environment resource from the database
func getEnvironment(ctx context.Context, environmentID string, dbClient database.Client) (*cdm.Environment, error) {
	env := &cdm.Environment{}
	res, err := dbClient.Get(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	if err = res.As(env); err != nil {
		return nil, err
	}
	return env, nil
}
