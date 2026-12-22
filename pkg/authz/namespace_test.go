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

package authz

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const (
	namespaceGroup = "/planes/radius/local/resourceGroups/team-a"
	platformGroup  = "/planes/radius/local/resourceGroups/platform"
	namespaceEnv   = platformGroup + "/providers/Radius.Core/environments/dev"
	namespaceApp   = namespaceGroup + "/providers/Radius.Core/applications/app"
)

func Test_NamespaceMappings_Validation(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name, input string
		valid       bool
	}
	tests := []testCase{
		{"unset", "mode: off", true},
		{"empty", "namespaceMappings: {}", true},
		{"deny all entry", "namespaceMappings:\n  team-a: {revision: 1}", true},
		{"entry is a sequence", "namespaceMappings:\n  team-a: []", false},
		{"valid", "namespaceMappings:\n  team-a:\n    revision: 1\n    resourceGroups: [" + namespaceGroup + "]\n    environments: [" + namespaceEnv + "]", true},
		{"invalid namespace", "namespaceMappings:\n  Team_A: {revision: 1}", false},
		{"long namespace", "namespaceMappings:\n  " + strings.Repeat("a", 64) + ": {revision: 1}", false},
		{"unknown field", "namespaceMappings:\n  team-a:\n    revision: 1\n    resourceGroup: []", false},
		{"duplicate namespace", "namespaceMappings:\n  team-a: {revision: 1}\n  team-a: {revision: 1}", false},
		{"relative group", "namespaceMappings:\n  team-a:\n    revision: 1\n    resourceGroups: [/resourceGroups/team-a]", false},
		{"placeholder group", "namespaceMappings:\n  team-a: {revision: 1, resourceGroups: ['/planes/radius/local/resourceGroups/{group}']}", false},
		{"wrong plane", "namespaceMappings:\n  team-a:\n    revision: 1\n    resourceGroups: [/planes/azure/local/resourceGroups/team-a]", false},
		{"group is resource", "namespaceMappings:\n  team-a:\n    revision: 1\n    resourceGroups: [" + namespaceApp + "]", false},
		{"environment is group", "namespaceMappings:\n  team-a:\n    revision: 1\n    environments: [" + namespaceGroup + "]", false},
		{"environment collection", "namespaceMappings:\n  team-a:\n    revision: 1\n    environments: [" + platformGroup + "/providers/Radius.Core/environments]", false},
		{"wrong environment type", "namespaceMappings:\n  team-a:\n    revision: 1\n    environments: [" + namespaceApp + "]", false},
		{"legacy environment", "namespaceMappings:\n  team-a:\n    revision: 1\n    environments: [" + platformGroup + "/providers/Applications.Core/environments/dev]", true},
		{"maximum revision", "namespaceMappings:\n  team-a: {revision: 9223372036854775807}", true},
	}
	for _, revision := range []string{"", "revision: 0", "revision: -1", "revision: 1.5", "revision: 9223372036854775808", "revision: true", "revision: '1'", "revision: null"} {
		tests = append(tests, testCase{revision, fmt.Sprintf("namespaceMappings:\n  team-a:\n    %s\n", revision), false})
	}
	for _, field := range []string{"resourceGroups", "environments"} {
		for _, list := range []string{"[null]", "[~]", "[!!null '']", "[&empty null, *empty]"} {
			tests = append(tests, testCase{field + list, fmt.Sprintf("namespaceMappings:\n  team-a: {revision: 1, %s: %s}", field, list), false})
		}
		tests = append(tests, testCase{field + " aliased null list", fmt.Sprintf("grants: &grants [null]\nnamespaceMappings:\n  team-a: {revision: 1, %s: *grants}", field), false})
		tests = append(tests, testCase{field + " aliased null element", fmt.Sprintf("empty: &empty null\nnamespaceMappings:\n  team-a: {revision: 1, %s: [*empty]}", field), false})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var options Options
			err := yaml.Unmarshal([]byte(tt.input), &options)
			if !tt.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			_, err = NewNamespacePolicy(options.NamespaceMappings)
			require.NoError(t, err)
		})
	}
	for _, suffix := range []string{"/", "/..", "?q=a", "#fragment", "%2fother", "*", " ", "/providers/X/y/z"} {
		t.Run("noncanonical "+suffix, func(t *testing.T) {
			_, err := NewNamespacePolicy(NamespaceMappings{
				"team-a": {Revision: 1, ResourceGroups: []string{namespaceGroup + suffix}},
			})
			require.Error(t, err)
		})
	}
	for _, invalid := range []int64{0, -1} {
		_, err := NewNamespacePolicy(NamespaceMappings{"team-a": {Revision: invalid}})
		require.ErrorContains(t, err, "positive mapping revision")
	}
}

func Test_NamespacePolicy_Check(t *testing.T) {
	t.Parallel()
	policy, err := NewNamespacePolicy(NamespaceMappings{
		"team-a": {Revision: 1, ResourceGroups: []string{strings.ToUpper(namespaceGroup)}, Environments: []string{strings.ToUpper(namespaceEnv)}},
		"empty":  {Revision: 1},
	})
	require.NoError(t, err)
	tests := []struct {
		name, namespace, group, environment string
		references                          []string
		allowed                             bool
	}{
		{"allowed", "team-a", namespaceGroup, namespaceEnv, []string{namespaceApp, namespaceEnv}, true},
		{"no environment", "team-a", namespaceGroup, "", nil, true},
		{"case insensitive Radius IDs", "team-a", strings.ToUpper(namespaceGroup), strings.ToUpper(namespaceEnv), []string{strings.ToUpper(namespaceApp)}, true},
		{"missing namespace", "other", namespaceGroup, "", nil, false},
		{"namespace case sensitive", "Team-a", namespaceGroup, "", nil, false},
		{"empty mapping", "empty", namespaceGroup, "", nil, false},
		{"no group", "team-a", "", namespaceEnv, nil, false},
		{"whitespace group", "team-a", " \t ", "", nil, false},
		{"another group", "team-a", platformGroup, namespaceEnv, nil, false},
		{"group prefix collision", "team-a", namespaceGroup + "-other", "", nil, false},
		{"group supplied as resource", "team-a", namespaceApp, "", nil, false},
		{"another environment", "team-a", namespaceGroup, namespaceEnv + "-prod", nil, false},
		{"environment is not a group grant", "team-a", platformGroup, "", nil, false},
		{"group is not an environment grant", "team-a", namespaceGroup, namespaceGroup + "/providers/Radius.Core/environments/prod", nil, false},
		{"group is not an environment reference grant", "team-a", namespaceGroup, "", []string{namespaceGroup + "/providers/Radius.Core/environments/prod"}, false},
		{"foreign resource reference", "team-a", namespaceGroup, "", []string{platformGroup + "/providers/Radius.Core/recipePacks/recipes"}, false},
		{"private dependency response", "team-a", namespaceGroup, "", []string{"/planes/radius/local/resourceGroups/private/providers/Radius.Core/recipePacks/hidden"}, false},
		{"private environment response", "team-a", namespaceGroup, "/planes/radius/local/resourceGroups/private/providers/Radius.Core/environments/hidden", nil, false},
		{"foreign environment reference", "team-a", namespaceGroup, "", []string{namespaceEnv + "-prod"}, false},
		{"environment child is not granted", "team-a", namespaceGroup, "", []string{namespaceEnv + "/children/child"}, false},
		{"environment extension is not granted", "team-a", namespaceGroup, "", []string{namespaceEnv + "/providers/Other/type/child"}, false},
		{"all references checked", "team-a", namespaceGroup, namespaceEnv, []string{namespaceApp, namespaceEnv, platformGroup}, false},
		{"empty reference", "team-a", namespaceGroup, "", []string{""}, false},
		{"resource collection reference", "team-a", namespaceGroup, "", []string{namespaceGroup + "/providers/Radius.Core/applications"}, false},
		{"relative reference", "team-a", namespaceGroup, "", []string{"/resourceGroups/team-a"}, false},
		{"noncanonical reference", "team-a", namespaceGroup, "", []string{namespaceApp + "/.."}, false},
		{"placeholder reference", "team-a", namespaceGroup, "", []string{namespaceGroup + "/providers/Radius.Core/applications/{app}"}, false},
		{"trailing slash", "team-a", namespaceGroup + "/", "", nil, false},
		{"encoded group", "team-a", strings.ReplaceAll(namespaceGroup, "team-a", "%74eam-a"), "", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			decision := policy.Check(tt.namespace, "deploy", NamespaceTargets{
				ResourceGroup: tt.group, Environment: tt.environment, References: tt.references,
			})
			require.Equal(t, tt.allowed, decision.Allowed)
			require.Equal(t, "deploy", decision.Action)
			if !tt.allowed {
				require.Equal(t, CodeAuthorizationFailed, decision.Code)
				target := tt.group
				if strings.TrimSpace(target) == "" {
					target = "namespace:" + tt.namespace
				}
				var denied *DeniedError
				require.ErrorAs(t, Apply(t.Context(), ModeEnforce, decision), &denied)
				body, err := denied.ErrorResponse()
				require.NoError(t, err)
				require.Equal(t, target, body.Error.Target)
				require.Equal(t, fmt.Sprintf("Authorization denied for action \"deploy\" on target \"%s\"", target), body.Error.Message)
				payload, err := json.Marshal(body)
				require.NoError(t, err)
				for _, reference := range tt.references {
					if reference != "" && !strings.Contains(target, reference) {
						require.NotContains(t, string(payload), reference)
					}
				}
				if tt.environment != "" {
					require.NotContains(t, string(payload), tt.environment)
				}
				require.Equal(t, target, decision.Target)
			}
		})
	}
}

func Test_NamespacePolicy_ImmutableAndModes(t *testing.T) {
	t.Parallel()
	mappings := NamespaceMappings{"team-a": {Revision: 1, ResourceGroups: []string{namespaceGroup}}}
	policy, err := NewNamespacePolicy(mappings)
	require.NoError(t, err)
	mappings["team-a"].ResourceGroups[0] = platformGroup
	mappings["team-a"] = NamespaceMapping{Revision: 2}
	delete(mappings, "team-a")
	revision, ok := policy.MappingRevision("team-a")
	require.True(t, ok)
	require.EqualValues(t, 1, revision)
	require.True(t, policy.Check("team-a", "deploy", NamespaceTargets{ResourceGroup: namespaceGroup}).Allowed)
	decision := policy.Check("team-a", "deploy", NamespaceTargets{ResourceGroup: platformGroup})
	require.False(t, decision.Allowed)
	for _, mode := range []Mode{"", ModeOff, ModeDryRun, ModeEnforce} {
		err := Apply(t.Context(), mode, decision)
		if mode == ModeEnforce {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
	var zero NamespacePolicy
	require.False(t, zero.Check("team-a", "deploy", NamespaceTargets{ResourceGroup: namespaceGroup}).Allowed)
}

func Test_NamespacePolicy_ControlPlaneSource(t *testing.T) {
	t.Parallel()
	for _, mode := range []Mode{ModeOff, ModeDryRun, ModeEnforce} {
		for _, distinct := range []bool{false, true} {
			options := Options{Mode: mode, Namespace: "release-radius", ControlPlaneNamespace: "custom-radius", TargetClusterIsDistinct: distinct}
			for _, namespace := range []string{"radius-system", "custom-radius", "release-radius"} {
				require.True(t, options.IsControllerSourceNamespace(namespace))
				options.NamespaceMappings = NamespaceMappings{namespace: {Revision: 1}}
				_, err := options.NewNamespacePolicy()
				require.ErrorContains(t, err, "control-plane source namespace")
			}
			options.NamespaceMappings = NamespaceMappings{"team-a": {Revision: 1, ResourceGroups: []string{namespaceGroup}}}
			require.False(t, options.IsControllerSourceNamespace("team-a"))
			policy, err := options.NewNamespacePolicy()
			require.NoError(t, err)
			require.True(t, policy.Check("team-a", "deploy", NamespaceTargets{ResourceGroup: namespaceGroup}).Allowed)
		}
	}
}

func Test_NamespaceMappings_Aliases(t *testing.T) {
	var options Options
	require.NoError(t, yaml.Unmarshal([]byte("namespaceMappings:\n  team-a:\n    revision: 1\n    resourceGroups: &groups ["+namespaceGroup+"]\n    environments: &shared ["+namespaceEnv+"]\n  team-b:\n    revision: 2\n    resourceGroups: *groups\n    environments: *shared\n  team-c: &mapping {revision: 3}\n  team-d: *mapping\n"), &options))
	require.Equal(t, options.NamespaceMappings["team-a"].ResourceGroups, options.NamespaceMappings["team-b"].ResourceGroups)
	require.Equal(t, options.NamespaceMappings["team-a"].Environments, options.NamespaceMappings["team-b"].Environments)
	require.Equal(t, options.NamespaceMappings["team-c"], options.NamespaceMappings["team-d"])
}

func Test_NamespacePolicy_ASCIIOnly(t *testing.T) {
	t.Parallel()
	group := "/planes/radius/local/resourceGroups/k"
	environment := group + "/providers/Radius.Core/environments/k"
	policy, err := NewNamespacePolicy(NamespaceMappings{
		"team-a": {Revision: 1, ResourceGroups: []string{group}, Environments: []string{environment}},
	})
	require.NoError(t, err)
	for _, target := range []string{
		"/planes/radius/local/resourceGroups/\u212a",
		group + "/providers/Radius.Core/environment\u017f/k",
		group + "/providers/Radius.Core/environments/\u212a",
	} {
		t.Run(target, func(t *testing.T) {
			_, err := NewNamespacePolicy(NamespaceMappings{"team-a": {Revision: 1, ResourceGroups: []string{target}}})
			require.Error(t, err)
			_, err = NewNamespacePolicy(NamespaceMappings{"team-a": {Revision: 1, Environments: []string{target}}})
			require.Error(t, err)
			for _, targets := range []NamespaceTargets{
				{ResourceGroup: target},
				{ResourceGroup: group, Environment: target},
				{ResourceGroup: group, References: []string{target}},
			} {
				require.False(t, policy.Check("team-a", "deploy", targets).Allowed)
			}
		})
	}
}
