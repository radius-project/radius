// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

const (
	multiGroupA = "/planes/radius/local/resourceGroups/team-a"
	multiGroupB = "/planes/radius/local/resourceGroups/team-b"
	multiEnvA   = multiGroupA + "/providers/Radius.Core/environments/env-a"
	multiEnvB   = multiGroupA + "/providers/Radius.Core/environments/env-b"
	multiAppA   = multiGroupA + "/providers/Radius.Core/applications/app-a"
	multiAppB   = multiGroupB + "/providers/Radius.Core/applications/app-b"
	multiTarget = multiGroupA + "/providers/Radius.Resources/widgets/w"
)

func multiScopeApproval(apps, envs []string, targets ...string) model.Approval {
	return model.Approval{
		Applications: apps,
		Environments: envs,
		Targets:      targets,
		Provenance:   &model.Provenance{Namespace: model.NamespaceKey{Name: "team-a"}},
	}
}

func TestCheckApprovalTargetsMultiScope(t *testing.T) {
	policy, err := authz.NewNamespacePolicy(authz.NamespaceMappings{
		"team-a": {Revision: 1, ResourceGroups: []string{multiGroupA, multiGroupB}, Environments: []string{multiEnvA, multiEnvB}},
	})
	require.NoError(t, err)
	narrow, err := authz.NewNamespacePolicy(authz.NamespaceMappings{
		"team-a": {Revision: 1, ResourceGroups: []string{multiGroupA}, Environments: []string{multiEnvA}},
	})
	require.NoError(t, err)

	allowed := map[string]model.Approval{
		"environment only":      multiScopeApproval(nil, []string{multiEnvA}, multiEnvA),
		"no application or env": multiScopeApproval(nil, nil, multiTarget),
		"two applications and two environments": multiScopeApproval(
			[]string{multiAppA, multiAppB}, []string{multiEnvA, multiEnvB}, multiAppA, multiAppB, multiEnvB),
	}
	for name, approval := range allowed {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, checkApprovalTargets(policy, approval))
		})
	}

	denied := map[string]model.Approval{
		"second environment unmapped": multiScopeApproval([]string{multiAppA}, []string{multiEnvA, multiEnvB}, multiAppA),
		"second application unmapped": multiScopeApproval([]string{multiAppA, multiAppB}, []string{multiEnvA}, multiAppA, multiAppB),
	}
	for name, approval := range denied {
		t.Run(name, func(t *testing.T) {
			require.Error(t, checkApprovalTargets(narrow, approval))
		})
	}
}

func TestOutputAttribution(t *testing.T) {
	multi := model.Approval{Applications: []string{multiAppA, multiAppB}, Environments: []string{multiEnvA, multiEnvB}}
	single := model.Approval{Application: multiAppA, Environment: multiEnvA}

	cases := []struct {
		name             string
		approval         model.Approval
		resourceID       string
		scope            model.OutputScope
		wantApp, wantEnv string
	}{
		{"single-scope record keeps its scalars", single, multiTarget, model.OutputScope{}, multiAppA, multiEnvA},
		{"output names its own scope", multi, multiTarget, model.OutputScope{Application: multiAppB, Environment: multiEnvB}, multiAppB, multiEnvB},
		{"output scope matched case-insensitively", multi, multiTarget, model.OutputScope{Environment: "/planes/radius/local/resourcegroups/team-a/providers/Radius.Core/environments/env-b"}, "", multiEnvB},
		{"environment resource is its own", multi, multiEnvB, model.OutputScope{}, "", multiEnvB},
		{"application resource is its own", multi, multiAppA, model.OutputScope{Environment: multiEnvA}, multiAppA, multiEnvA},
		{"unapproved scope is ignored", multi, multiTarget, model.OutputScope{Environment: multiGroupA + "/providers/Radius.Core/environments/other"}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, env := outputAttribution(tc.approval, tc.resourceID, tc.scope)
			require.Equal(t, tc.wantApp, app)
			require.Equal(t, tc.wantEnv, env)
		})
	}
}
