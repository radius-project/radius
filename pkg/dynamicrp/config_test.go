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

package dynamicrp

import (
	"fmt"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"helm.sh/helm/v4/pkg/chart/common"
	valuesutil "helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
)

func Test_NamespaceMappings_RenderedReleaseNamespace(t *testing.T) {
	chart, err := loader.Load("../../deploy/Chart")
	require.NoError(t, err)
	for _, mode := range []string{"off", "dryRun", "enforce"} {
		values, err := valuesutil.ToRenderValues(chart, map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": mode == "enforce", "dryRun": mode == "dryRun"}}},
			common.ReleaseOptions{Name: "radius", Namespace: "release-radius", IsInstall: true}, common.DefaultCapabilities)
		require.NoError(t, err)
		rendered, err := engine.Render(chart, values)
		require.NoError(t, err)
		for _, component := range []string{"ucp", "controller"} {
			var configMap struct{ Data map[string]string }
			require.NoError(t, yaml.Unmarshal([]byte(rendered["radius/templates/"+component+"/configmaps.yaml"]), &configMap))
			var config struct{ Authorization authz.Options }
			require.NoError(t, yaml.Unmarshal([]byte(configMap.Data[component+"-config.yaml"]), &config))
			if mode == "off" {
				require.Empty(t, config.Authorization.Namespace)
				require.Equal(t, authz.ModeOff, config.Authorization.EffectiveMode())
				// Off-mode custom releases must explicitly configure the identity namespace.
				require.NoError(t, yaml.Unmarshal([]byte("namespace: release-radius\n"), &config.Authorization))
			}
			require.Equal(t, "release-radius", config.Authorization.Namespace)
			for _, source := range []string{"release-radius", "team-a"} {
				config.Authorization.NamespaceMappings = authz.NamespaceMappings{source: {Revision: 1}}
				input, err := yaml.Marshal(config)
				require.NoError(t, err)
				_, err = ucp.LoadConfig(input)
				require.Equal(t, source == "release-radius", err != nil, "%s/%s/%s", mode, component, source)
			}
		}
	}
}

func Test_LoadConfig_NamespaceMappings(t *testing.T) {
	tests := map[string]bool{
		"authorization:\n  namespaceMappings:\n    team-a: {revision: 1, resourceGroups: [/planes/radius/local/resourceGroups/team-a]}\n": true,
		"authorization:\n  namespaceMappings:\n    team-a: {revision: 1, resourceGroups: [/resourceGroups/other]}\n":                      false,
		"authorization:\n  namespaceMappings:\n    team-a: {revision: 1, unknown: []}\n":                                                  false,
		"authorization:\n  controlPlaneNamespace: custom-radius\n  namespaceMappings:\n    custom-radius: {revision: 1}\n":                false,
		"authorization:\n  namespaceMappings:\n    custom-radius: {revision: 1}\n  controlPlaneNamespace: custom-radius\n":                false,
	}
	for _, mode := range []string{"off", "dryRun", "enforce"} {
		for _, namespace := range []string{"radius-system", "explicit-radius", "release-radius", "team-a"} {
			tests[fmt.Sprintf("authorization:\n  mode: %s\n  namespace: release-radius\n  controlPlaneNamespace: explicit-radius\n  namespaceMappings:\n    %s: {revision: 1}\n", mode, namespace)] = namespace == "team-a"
		}
	}
	for input, valid := range tests {
		dynamicConfig, dynamicErr := LoadConfig([]byte(input))
		ucpConfig, ucpErr := ucp.LoadConfig([]byte(input))
		require.Equal(t, valid, dynamicErr == nil, "%s: %v", input, dynamicErr)
		require.Equal(t, dynamicErr != nil, ucpErr != nil, "%s: %v", input, ucpErr)
		if valid {
			require.EqualValues(t, 1, dynamicConfig.Authorization.NamespaceMappings["team-a"].Revision)
			require.Equal(t, dynamicConfig.Authorization.NamespaceMappings, ucpConfig.Authorization.NamespaceMappings)
		}
	}
}

func Test_LoadConfig_AuthorizationMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    authz.Mode
		wantErr bool
	}{
		{name: "missing defaults to off", input: "logging:\n  level: info\n", want: authz.ModeOff},
		{name: "off", input: "authorization:\n  mode: off\n", want: authz.ModeOff},
		{name: "dryRun", input: "authorization:\n  mode: dryRun\n", want: authz.ModeDryRun},
		{name: "enforce", input: "authorization:\n  mode: enforce\n", want: authz.ModeEnforce},
		{name: "invalid", input: "authorization:\n  mode: audit\n", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			config, err := LoadConfig([]byte(tt.input))
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.want, config.Authorization.EffectiveMode())
		})
	}
}
