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

package hostoptions

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
)

func Test_loadConfig_AuthorizationMode(t *testing.T) {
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

			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.input), 0o600))

			config, err := loadConfig(path)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.want, config.Authorization.EffectiveMode())
		})
	}
}

func Test_loadConfig_GitOpsSources(t *testing.T) {
	t.Parallel()
	const source = "  gitopsSources:\n  - namespace: flux-system\n    name: platform\n    url: https://github.com/example/platform\n    revision: 1\n    destinations: [%s]\n"
	tests := []struct {
		name, input string
		wantErr     bool
	}{
		{"valid", "authorization:\n" + fmt.Sprintf(source, "team-a"), false},
		{"empty destinations", "authorization:\n" + fmt.Sprintf(source, ""), true},
		{"default control plane destination", "authorization:\n" + fmt.Sprintf(source, "radius-system"), true},
		{"custom control plane destination after sources", "authorization:\n" + fmt.Sprintf(source, "custom-radius") + "  controlPlaneNamespace: custom-radius\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.input), 0o600))
			config, err := loadConfig(path)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			policy, err := config.Authorization.NewGitOpsSourcePolicy()
			require.NoError(t, err)
			grant, decision := policy.Source("controller/gitops", "flux-system", "platform", "https://github.com/example/platform")
			require.True(t, decision.Allowed)
			require.True(t, grant.CheckDestination("controller/gitops", "team-a").Allowed)
		})
	}
}

func Test_loadConfig_NamespaceMappings(t *testing.T) {
	t.Parallel()
	const group = "/planes/radius/local/resourceGroups/team-a"
	path := filepath.Join(t.TempDir(), "config.yaml")
	for input, valid := range map[string]bool{
		"authorization:\n  namespaceMappings:\n    team-a:\n      revision: 1\n      resourceGroups: [" + group + "]\n":         true,
		"authorization:\n  namespaceMappings:\n    team-a:\n      revision: 1\n      resourceGroups: [/resourceGroups/other]\n": false,
		"authorization:\n  namespaceMappings:\n    team-a:\n      revision: 1\n      unknown: []\n":                             false,
		"authorization:\n  namespaceMappings:\n    radius-system: {revision: 1}\n":                                              false,
		"authorization:\n  controlPlaneNamespace: custom-radius\n  namespaceMappings:\n    custom-radius: {revision: 1}\n":      false,
		"authorization:\n  namespaceMappings:\n    custom-radius: {revision: 1}\n  controlPlaneNamespace: custom-radius\n":      false,
	} {
		require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
		_, err := loadConfig(path)
		require.Equal(t, valid, err == nil, "%s: %v", input, err)
	}
}
