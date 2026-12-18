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

package mechanics_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	radiustest "github.com/radius-project/radius/test"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/testutil"
	"github.com/radius-project/radius/test/validation"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func Test_Kubernetes_Extensibility(t *testing.T) {
	template := "testdata/k8s-extensibility/connection-string.bicep"
	name := "corerp-mechanics-k8s-extensibility"

	expectedSecretLabels := map[string]string{
		"format": "k8s-extension",
	}

	expectedSecretAnnotations := map[string]string{
		"testAnnotation": "testAnnotation",
	}

	test := rp.NewRPTest(t, name, []rp.TestStep{
		{
			Executor:           step.NewDeployExecutor(template),
			RPResources:        &validation.RPResourceSet{},
			K8sOutputResources: loadResources("testdata/k8s-extensibility", ".output.yaml"),
			// No output resources are expected.
			SkipKubernetesOutputResourceValidation: true,
			// Added this step to verify the labels on the secret.
			PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
				secretNamespace := "corerp-mechanics-k8s-extensibility"
				secretName := "redis-conn"
				secret, err := test.Options.K8sClient.CoreV1().Secrets(secretNamespace).Get(ctx, secretName, metav1.GetOptions{})
				require.NoError(t, err)

				labels := secret.GetLabels()
				require.Len(t, labels, 1)
				require.Equal(t, expectedSecretLabels, labels)

				annotations := secret.GetAnnotations()
				require.Len(t, annotations, 1)
				require.Equal(t, expectedSecretAnnotations, annotations)
			},
		},
	}, loadResources("testdata/k8s-extensibility", ".input.yaml")...)

	mode, err := testutil.AuthzInstallMode()
	require.NoError(t, err)
	if mode == authz.ModeEnforce {
		// The template deploys only Kubernetes resources and names no Radius environment. Enforce
		// accepts Kubernetes resources only in a namespace an environment of the deployment
		// binds, so UCP rejects the deployment with guidance before it creates anything. This is
		// a documented difference from Off and dryRun.
		test.Steps[0].Executor = step.NewFuncExecutor(func(ctx context.Context, t *testing.T, options radiustest.TestOptions) {
			cwd, err := os.Getwd()
			require.NoError(t, err)
			cli := radcli.NewCLI(t, options.ConfigFilePath)
			err = cli.Deploy(ctx, filepath.Join(cwd, template), "", "")
			require.ErrorContains(t, err, "must also declare or reference a Radius environment or application")

			_, err = options.K8sClient.CoreV1().Secrets(name).Get(ctx, "redis-conn", metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "the rejected deployment must not create its Secret: %v", err)
		})
		test.Steps[0].K8sOutputResources = nil
		test.Steps[0].SkipObjectValidation = true
		test.Steps[0].PostStepVerify = nil
	}

	test.Test(t)
}

func loadResources(dir string, suffix string) []unstructured.Unstructured {
	objects := []unstructured.Unstructured{}
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, _ error) error {
		if !strings.HasSuffix(info.Name(), suffix) {
			return nil
		}
		var r unstructured.Unstructured
		b, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		_ = yaml.Unmarshal(b, &r.Object)
		objects = append(objects, r)
		return nil
	})
	return objects
}
