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

package reconciler

import (
	"context"
	"strconv"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
)

const (
	// DeploymentResourceDeployingAnnotation is set on owned DeploymentResources while their
	// parent DeploymentTemplate is actively deploying a new generation. Health checks and
	// display-label sync treat an annotated resource as Updating/Progressing instead of
	// Ready from a previous generation.
	DeploymentResourceDeployingAnnotation = "radapp.io/deploying-generation"

	// DeploymentTemplateSourceRevisionAnnotation is an optional annotation on a
	// DeploymentTemplate carrying the Git commit hash / source revision being deployed.
	DeploymentTemplateSourceRevisionAnnotation = "radapp.io/source-revision"
)

// markOwnedResourcesDeploying stamps DeploymentResourceDeployingAnnotation with the
// parent's source revision (from radapp.io/source-revision when present) or current
// generation on every DeploymentResource owned by deploymentTemplate.
func markOwnedResourcesDeploying(ctx context.Context, reader client.Reader, c client.Client, deploymentTemplate *radappiov1alpha3.DeploymentTemplate) error {
	rev := strings.TrimSpace(deploymentTemplate.Annotations[DeploymentTemplateSourceRevisionAnnotation])
	if rev == "" {
		rev = strconv.FormatInt(deploymentTemplate.Generation, 10)
	}
	return setOwnedResourcesDeployingGeneration(ctx, reader, c, deploymentTemplate, rev)
}

// clearOwnedResourcesDeploying removes DeploymentResourceDeployingAnnotation from every
// DeploymentResource owned by deploymentTemplate.
func clearOwnedResourcesDeploying(ctx context.Context, reader client.Reader, c client.Client, deploymentTemplate *radappiov1alpha3.DeploymentTemplate) error {
	return setOwnedResourcesDeployingGeneration(ctx, reader, c, deploymentTemplate, "")
}

// setOwnedResourcesDeployingGeneration sets or clears DeploymentResourceDeployingAnnotation
// on every non-deleting DeploymentResource owned by deploymentTemplate.
func setOwnedResourcesDeployingGeneration(ctx context.Context, reader client.Reader, c client.Client, deploymentTemplate *radappiov1alpha3.DeploymentTemplate, value string) error {
	if reader == nil {
		reader = c
	}
	list := &radappiov1alpha3.DeploymentResourceList{}
	if err := reader.List(ctx, list, client.InNamespace(deploymentTemplate.Namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		dr := &list.Items[i]
		if !isOwnedBy(*dr, deploymentTemplate) || dr.DeletionTimestamp != nil {
			continue
		}
		current := dr.Annotations[DeploymentResourceDeployingAnnotation]
		if current == value {
			continue
		}
		base := dr.DeepCopy()
		if value == "" {
			delete(dr.Annotations, DeploymentResourceDeployingAnnotation)
		} else {
			if dr.Annotations == nil {
				dr.Annotations = map[string]string{}
			}
			dr.Annotations[DeploymentResourceDeployingAnnotation] = value
		}
		if err := c.Patch(ctx, dr, client.MergeFrom(base)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
