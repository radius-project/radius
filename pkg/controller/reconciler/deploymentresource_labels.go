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
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	// DeploymentResourceTypeLabel is stamped on every DeploymentResource with the
	// Radius resource type (/ replaced by ., e.g. "Radius.Compute.containers") so
	// GitOps UIs can render it under the resource name.
	DeploymentResourceTypeLabel = "radapp.io/resource-type"

	// DeploymentResourcePhraseLabel mirrors status.phrase so GitOps UIs can display
	// the provisioning state alongside the resource type.
	DeploymentResourcePhraseLabel = "radapp.io/phrase"
)

// syncDisplayLabels ensures the DeploymentResource carries radapp.io/resource-type and
// radapp.io/phrase labels matching its current spec.id and status.phrase. While the
// parent DeploymentTemplate is deploying a new generation (marked by
// DeploymentResourceDeployingAnnotation), a previously Ready resource reports Updating.
func syncDisplayLabels(ctx context.Context, c client.Client, deploymentResource *radappiov1alpha3.DeploymentResource) error {
	phrase := string(deploymentResource.Status.Phrase)
	if v := deploymentResource.Annotations[DeploymentResourceDeployingAnnotation]; v != "" && deploymentResource.Status.Phrase == radappiov1alpha3.DeploymentResourcePhraseReady {
		phrase = "Updating"
	}
	desired := map[string]string{
		DeploymentResourcePhraseLabel: phrase,
	}
	if id, err := resources.ParseResource(deploymentResource.Spec.Id); err == nil && id.Type() != "" {
		if t := strings.ReplaceAll(id.Type(), "/", "."); len(validation.IsValidLabelValue(t)) == 0 {
			desired[DeploymentResourceTypeLabel] = t
		}
	}

	needPatch := false
	for k, v := range desired {
		if deploymentResource.Labels[k] != v {
			needPatch = true
			break
		}
	}
	if !needPatch {
		return nil
	}

	base := deploymentResource.DeepCopy()
	if deploymentResource.Labels == nil {
		deploymentResource.Labels = map[string]string{}
	}
	for k, v := range desired {
		deploymentResource.Labels[k] = v
	}
	return c.Patch(ctx, deploymentResource, client.MergeFrom(base))
}
