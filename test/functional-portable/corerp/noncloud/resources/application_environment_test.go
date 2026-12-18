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

package resource_test

import (
	"testing"

	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/validation"
)

func Test_ApplicationAndEnvironment(t *testing.T) {
	template := "testdata/corerp-resources-app-env.bicep"
	name := "corerp-resources-app-env"

	test := rp.NewRPTest(t, name, []rp.TestStep{
		{
			Executor: step.NewDeployExecutor(template),
			RPResources: &validation.RPResourceSet{
				Resources: []validation.RPResource{
					{
						Name: "corerp-resources-app-env-app",
						Type: validation.CoreApplicationsResource,
					},
					{
						Name: "corerp-resources-app-env-env",
						Type: validation.CoreEnvironmentsResource,
					},
				},
			},
			// Application and Environment should not render any K8s Objects directly
			K8sObjects: &validation.K8sObjectSet{},
		},
	})

	// The template's environment claims the namespace RPTest creates for the test.
	test.PreSetup = rp.NewEnvironmentNamespacePreSetup(name+"-env", name)

	test.Test(t)
}
