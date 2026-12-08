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
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func gitopsSource() GitOpsSource {
	return GitOpsSource{
		Namespace: "flux-system", Name: "platform", URL: "https://github.com/example/platform",
		Revision: 1, Destinations: []string{"team-a", "team-b"},
	}
}

func TestNewGitOpsSourcePolicy_Validation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		options Options
		edit    func(*GitOpsSource)
		second  bool
	}{
		{name: "uppercase namespace", edit: func(s *GitOpsSource) { s.Namespace = "Flux-System" }},
		{name: "invalid name", edit: func(s *GitOpsSource) { s.Name = "Platform_Repo" }},
		{name: "zero revision", edit: func(s *GitOpsSource) { s.Revision = 0 }},
		{name: "empty destinations", edit: func(s *GitOpsSource) { s.Destinations = nil }},
		{name: "uppercase destination", edit: func(s *GitOpsSource) { s.Destinations = []string{"Team-A"} }},
		{name: "duplicate destination", edit: func(s *GitOpsSource) { s.Destinations = []string{"team-a", "team-a"} }},
		{name: "default control-plane destination", edit: func(s *GitOpsSource) { s.Destinations = []string{"radius-system"} }},
		{name: "custom control-plane destination", options: Options{ControlPlaneNamespace: "custom-radius"},
			edit: func(s *GitOpsSource) { s.Destinations = []string{"custom-radius"} }},
		{name: "distinct target cluster keeps control-plane exclusion", options: Options{TargetClusterIsDistinct: true},
			edit: func(s *GitOpsSource) { s.Destinations = []string{"radius-system"} }},
		{name: "control-plane source namespace", edit: func(s *GitOpsSource) { s.Namespace = "radius-system" }},
		{name: "controller namespace source without control-plane namespace", options: Options{Namespace: "release-radius"},
			edit: func(s *GitOpsSource) { s.Namespace = "release-radius" }},
		{name: "controller namespace destination with different control-plane namespace",
			options: Options{Namespace: "release-radius", ControlPlaneNamespace: "custom-radius"},
			edit:    func(s *GitOpsSource) { s.Destinations = []string{"release-radius"} }},
		{name: "invalid URL", edit: func(s *GitOpsSource) { s.URL = "git@github.com:example/platform.git" }},
		{name: "duplicate source", second: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := gitopsSource()
			if tt.edit != nil {
				tt.edit(&source)
			}
			tt.options.GitOpsSources = GitOpsSources{source}
			if tt.second {
				tt.options.GitOpsSources = append(tt.options.GitOpsSources, gitopsSource())
			}
			_, err := tt.options.NewGitOpsSourcePolicy()
			require.Error(t, err)
		})
	}
}

func TestGitOpsSourcePolicy_Source(t *testing.T) {
	t.Parallel()
	policy, err := (Options{Namespace: "release-radius", ControlPlaneNamespace: "custom-radius", GitOpsSources: GitOpsSources{gitopsSource()}}).NewGitOpsSourcePolicy()
	require.NoError(t, err)

	grant, decision := policy.Source("controller/gitops", "flux-system", "platform", "HTTPS://GitHub.com:443/example/platform")
	require.True(t, decision.Allowed)
	require.Equal(t, int64(1), grant.Revision())
	require.True(t, grant.CheckDestination("controller/gitops", "team-b").Allowed)
	denied := grant.CheckDestination("controller/gitops", "team-c")
	require.False(t, denied.Allowed)
	require.Equal(t, v1.CodeAuthorizationFailed, denied.Code)
	require.Equal(t, RuleGitOpsSource, denied.Rule)

	for _, tc := range []struct{ name, namespace, repo, url string }{
		{"unregistered name", "flux-system", "other", "https://github.com/example/platform"},
		{"same name other namespace", "team-a", "platform", "https://github.com/example/platform"},
		{"different repository", "flux-system", "platform", "https://github.com/example/other"},
		{".git suffix differs", "flux-system", "platform", "https://github.com/example/platform.git"},
		{"self-hosted .git suffix differs", "flux-system", "platform", "https://github.com/example/platform/.git"},
		{"trailing slash", "flux-system", "platform", "https://github.com/example/platform/"},
		{"path case differs", "flux-system", "platform", "https://github.com/Example/platform"},
		{"different host", "flux-system", "platform", "https://github.example/example/platform"},
		{"different port", "flux-system", "platform", "https://github.com:8443/example/platform"},
		{"different scheme", "flux-system", "platform", "http://github.com/example/platform"},
		{"unparseable URL", "flux-system", "platform", "://"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			grant, decision := policy.Source("controller/gitops", tc.namespace, tc.repo, tc.url)
			require.Nil(t, grant)
			require.Zero(t, grant.Revision())
			require.False(t, decision.Allowed)
			require.Equal(t, v1.CodeAuthorizationFailed, decision.Code)
			require.Equal(t, RuleGitOpsSource, decision.Rule)
			require.False(t, grant.CheckDestination("controller/gitops", "team-a").Allowed, "no grant permits nothing")
		})
	}

	var unavailable *GitOpsSourcePolicy
	grant, decision = unavailable.Source("controller/gitops", "flux-system", "platform", "https://github.com/example/platform")
	require.Nil(t, grant)
	require.Equal(t, v1.CodeAuthorizationUnavailable, decision.Code)
	_, decision = (&GitOpsSourcePolicy{}).Source("controller/gitops", "flux-system", "platform", "https://github.com/example/platform")
	require.Equal(t, v1.CodeAuthorizationFailed, decision.Code, "the zero value denies")
}

func TestNormalizeGitOpsURL(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"https://github.com/example/platform":            "https://github.com/example/platform",
		"https://GITHUB.com/example/platform.git":        "https://github.com/example/platform.git",
		"ssh://git@github.com:22/example/platform.git":   "ssh://git@github.com/example/platform.git",
		"ssh://git@github.com:2222/example/platform":     "ssh://git@github.com:2222/example/platform",
		"http://[::1]:80/example/platform":               "http://[::1]/example/platform",
		"https://user@github.example/example/platform":   "https://user@github.example/example/platform",
		"https://github.example/scm/Team/Platform%20Two": "https://github.example/scm/Team/Platform%20Two",
	} {
		got, err := NormalizeGitOpsURL(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
	for _, raw := range []string{
		"", "github.com/example/platform", "git@github.com:example/platform", "file:///tmp/platform",
		"https://user:secret@github.com/example/platform", "https://github.com/example/platform?ref=main",
		"https://github.com/example/platform#main", "https:///example/platform", "https://github.com",
		"https://github.com/example/../platform", "https://github.com/example/platform/",
		"https://github.com/", "https://x:secret@[bad/secret",
	} {
		_, err := NormalizeGitOpsURL(raw)
		require.Error(t, err, raw)
		require.NotContains(t, err.Error(), "secret", "errors must not echo credentials")
	}
}

func TestGitOpsSources_UnmarshalYAML(t *testing.T) {
	t.Parallel()
	valid := "gitopsSources:\n- namespace: flux-system\n  name: platform\n  url: https://github.com/example/platform\n  revision: 3\n  destinations: [team-a]\n"
	var options Options
	require.NoError(t, yaml.Unmarshal([]byte(valid), &options))
	require.Equal(t, int64(3), options.GitOpsSources[0].Revision)

	for name, input := range map[string]string{
		"float revision":   "gitopsSources:\n- {namespace: flux-system, name: platform, url: 'https://github.com/example/platform', revision: 1.0, destinations: [team-a]}\n",
		"string revision":  "gitopsSources:\n- {namespace: flux-system, name: platform, url: 'https://github.com/example/platform', revision: '1', destinations: [team-a]}\n",
		"missing revision": "gitopsSources:\n- {namespace: flux-system, name: platform, url: 'https://github.com/example/platform', destinations: [team-a]}\n",
		"unknown field":    "gitopsSources:\n- {namespace: flux-system, name: platform, url: 'https://github.com/example/platform', revision: 1, destinations: [team-a], branch: main}\n",
		"scalar entry":     "gitopsSources:\n- platform\n",
		"invalid registry": "gitopsSources:\n- {namespace: flux-system, name: platform, url: 'https://github.com/example/platform', revision: 1, destinations: []}\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var options Options
			require.Error(t, yaml.Unmarshal([]byte(input), &options))
		})
	}
}
