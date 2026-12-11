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

package common

import (
	"bytes"
	"testing"

	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/stretchr/testify/require"
)

func Test_WorkspaceFormat(t *testing.T) {
	obj := workspaces.Workspace{
		Name: "test",
		Connection: map[string]any{
			"kind":    workspaces.KindKubernetes,
			"context": "test-context",
		},
		Scope:       "/planes/radius/local/resourceGroups/test-group",
		Environment: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/test",
	}

	buffer := &bytes.Buffer{}
	err := output.Write(output.FormatTable, obj, buffer, WorkspaceFormat())
	require.NoError(t, err)

	expected := "WORKSPACE  KIND        KUBECONTEXT   GROUP       ENVIRONMENT\ntest       kubernetes  test-context  test-group  test\n"
	require.Equal(t, expected, buffer.String())
}

func Test_WorkspaceListFormat(t *testing.T) {
	objs := []workspaces.Workspace{
		{
			Name:        "dev",
			Connection:  map[string]any{"kind": workspaces.KindKubernetes, "context": "dev-context"},
			Scope:       "/planes/radius/local/resourceGroups/dev-group",
			Environment: "/planes/radius/local/resourceGroups/dev-group/providers/Applications.Core/environments/dev",
		},
		{
			Name:        "test",
			Connection:  map[string]any{"kind": workspaces.KindKubernetes, "context": "test-context"},
			Scope:       "/planes/radius/local/resourceGroups/test-group",
			Environment: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/test",
		},
	}

	buffer := &bytes.Buffer{}
	err := output.Write(output.FormatTable, objs, buffer, WorkspaceListFormat("test"))
	require.NoError(t, err)

	expected := "WORKSPACE  KIND        KUBECONTEXT   GROUP       ENVIRONMENT  CURRENT\ndev        kubernetes  dev-context   dev-group   dev          \ntest       kubernetes  test-context  test-group  test         *\n"
	require.Equal(t, expected, buffer.String())
}

func Test_CurrentWorkspaceTransformer(t *testing.T) {
	tests := []struct {
		name     string
		current  string
		input    string
		expected string
	}{
		{name: "exact match", current: "test", input: "test", expected: "*"},
		{name: "mixed-case default", current: "Test", input: "test", expected: "*"},
		{name: "unicode folding", current: "Straße", input: "strasse", expected: "*"},
		{name: "no default", current: "", input: "test", expected: ""},
		{name: "default not in list", current: "missing", input: "test", expected: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transformer := &CurrentWorkspaceTransformer{Current: tt.current}
			require.Equal(t, tt.expected, transformer.Transform(tt.input))
		})
	}
}

func Test_WorkspaceListFormat_JSONUnchanged(t *testing.T) {
	objs := []workspaces.Workspace{
		{
			Name:        "dev",
			Connection:  map[string]any{"kind": workspaces.KindKubernetes, "context": "dev-context"},
			Scope:       "/planes/radius/local/resourceGroups/dev-group",
			Environment: "/planes/radius/local/resourceGroups/dev-group/providers/Applications.Core/environments/dev",
		},
	}

	withCurrent := &bytes.Buffer{}
	err := output.Write(output.FormatJson, objs, withCurrent, WorkspaceListFormat("dev"))
	require.NoError(t, err)

	withoutCurrent := &bytes.Buffer{}
	err = output.Write(output.FormatJson, objs, withoutCurrent, WorkspaceFormat())
	require.NoError(t, err)

	require.Equal(t, withoutCurrent.String(), withCurrent.String())
}
