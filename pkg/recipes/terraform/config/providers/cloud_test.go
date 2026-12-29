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

package providers

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cloud/auth"
	"github.com/radius-project/radius/pkg/cloud/definition"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

func TestRenderTerraform(t *testing.T) {
	tf := &definition.Terraform{Source: "hashicorp/google", Config: map[string]string{
		"region":      "{scope.location}",
		"project":     "{scope.projects}",
		"credentials": "{credential.key}",
	}}
	scope, err := resources.ParseScope("/planes/gcp/gcp/projects/p1/locations/us-central1")
	require.NoError(t, err)
	credential := &auth.Stored{Kind: "serviceAccountKey", Data: map[string]string{"key": "{...}"}}

	config, err := RenderTerraform(tf, scope, credential)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"region": "us-central1", "project": "p1", "credentials": "{...}"}, config)
	require.Equal(t, "google", TerraformName(tf.Source))

	_, err = RenderTerraform(tf, scope, nil)
	require.ErrorContains(t, err, "no registered credential has the field key")

	tf.Config = map[string]string{"zone": "{scope.zone}"}
	_, err = RenderTerraform(tf, scope, credential)
	require.ErrorContains(t, err, "has no zone")
}
