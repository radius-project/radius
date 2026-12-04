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
	"github.com/radius-project/radius/pkg/cli/objectformats"
	"github.com/radius-project/radius/pkg/cli/output"
	"golang.org/x/text/cases"
)

// WorkspaceFormat returns a FormatterOptions object which contains a list of columns to be used for displaying
// workspace information such as name, kind, kubecontext, group, and environment.
func WorkspaceFormat() output.FormatterOptions {
	return output.FormatterOptions{
		Columns: []output.Column{
			{
				Heading:  "WORKSPACE",
				JSONPath: "{ .Name }",
			},
			{
				Heading:  "KIND",
				JSONPath: "{ .Connection.kind }",
			},
			{
				Heading:  "KUBECONTEXT",
				JSONPath: "{ .Connection.context }",
			},
			{
				Heading:     "GROUP",
				JSONPath:    "{ .Scope }",
				Transformer: &objectformats.ResourceScopeToResourceGroupNameTransformer{},
			},
			{
				Heading:     "ENVIRONMENT",
				JSONPath:    "{ .Environment }",
				Transformer: &objectformats.ResourceIDToResourceNameTransformer{},
			},
		},
	}
}

// CurrentWorkspaceTransformer marks the current (default) workspace in a list of workspaces. It is applied to the
// workspace name and returns "*" when the name is the current workspace and an empty string otherwise.
type CurrentWorkspaceTransformer struct {
	// Current is the name of the current workspace.
	Current string
}

// Transform returns "*" when input is the current workspace and an empty string otherwise.
func (t *CurrentWorkspaceTransformer) Transform(input string) string {
	if t.Current != "" && cases.Fold().String(input) == cases.Fold().String(t.Current) {
		return "*"
	}

	return ""
}

// WorkspaceListFormat returns the FormatterOptions used by "rad workspace list". It has the columns of WorkspaceFormat
// plus a CURRENT column that marks the workspace named current.
func WorkspaceListFormat(current string) output.FormatterOptions {
	options := WorkspaceFormat()
	options.Columns = append(options.Columns, output.Column{
		Heading:     "CURRENT",
		JSONPath:    "{ .Name }",
		Transformer: &CurrentWorkspaceTransformer{Current: current},
	})

	return options
}
