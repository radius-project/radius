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

package cloud

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/plugin/folder"
)

func Test_BrowserCheck(t *testing.T) {
	tests := []struct {
		name   string
		header http.Header
		body   string
		want   bool
	}{
		{"challenge header", http.Header{"Cdn-Challenge": {"true"}}, "", true},
		{"html with a script", http.Header{"Content-Type": {"text/html"}}, "<html><SCRIPT src=x></script>", true},
		{"plain refusal", http.Header{"Content-Type": {"text/plain"}}, "forbidden", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, browserCheck(&http.Response{Header: tt.header}, []byte(tt.body)))
		})
	}
}

const widgetDiscovery = `{
  "discoveryVersion": "v1", "title": "Widgets API", "rootUrl": "https://widgets.example.com/", "servicePath": "",
  "resources": {"projects": {"resources": {"widgets": {"methods": {
    "get":    {"httpMethod": "GET",    "path": "v1/projects/{project}/widgets/{widget}", "parameters": {"project": {"location": "path"}, "widget": {"location": "path"}}, "response": {"$ref": "Widget"}},
    "create": {"httpMethod": "POST",   "path": "v1/projects/{project}/widgets", "parameters": {"project": {"location": "path"}, "widgetId": {"location": "query"}}, "request": {"$ref": "Widget"}, "response": {"$ref": "Widget"}},
    "patch":  {"httpMethod": "PATCH",  "path": "v1/projects/{project}/widgets/{widget}", "parameters": {"project": {"location": "path"}, "widget": {"location": "path"}}, "request": {"$ref": "Widget"}, "response": {"$ref": "Widget"}},
    "delete": {"httpMethod": "DELETE", "path": "v1/projects/{project}/widgets/{widget}", "parameters": {"project": {"location": "path"}, "widget": {"location": "path"}}}
  }}}}},
  "schemas": {"Widget": {"id": "Widget", "type": "object", "properties": {"name": {"type": "string"}, "size": {"type": "integer"}}}}
}`

func logged(o *output.MockOutput) string {
	lines := []string{}
	for _, w := range o.Writes {
		if l, ok := w.(output.LogOutput); ok {
			lines = append(lines, fmt.Sprintf(l.Format, l.Params...))
		}
	}
	return strings.Join(lines, "\n")
}

// With no spec, init sets up the folder and the skill, which finds the specs and runs init again with them.
func Test_Init_WithoutSpecs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugin-widgets")
	out := &output.MockOutput{}
	r := &InitRunner{Output: out, Name: "widgets", Dir: dir}
	require.NoError(t, r.Run(t.Context()))
	for _, file := range []string{"cloud.yaml", "fixes/README.md", "tests/README.md", skillPath} {
		require.FileExists(t, filepath.Join(dir, file))
	}
	loaded, err := folder.Load(dir)
	require.NoError(t, err)
	require.Empty(t, loaded.Cloud.Specs)
	require.Equal(t, "Widgets", loaded.Cloud.DisplayName)
	text := logged(out)
	require.Contains(t, text, "Finish the Widgets plugin, and add <the services you need>.")
	require.Contains(t, text, "--spec")

	// The skill then runs init again with the specs it found, in the same folder.
	spec := filepath.Join(t.TempDir(), "widgets.json")
	require.NoError(t, os.WriteFile(spec, []byte(widgetDiscovery), 0o644))
	out = &output.MockOutput{}
	r = &InitRunner{Output: out, Name: "widgets", Dir: dir, Specs: []string{spec}}
	require.NoError(t, r.Run(t.Context()))
	loaded, err = folder.Load(dir)
	require.NoError(t, err)
	require.Len(t, loaded.Cloud.Specs, 1)
	require.Equal(t, []string{"projects"}, loaded.Cloud.Scope)
	require.Len(t, loaded.Cloud.Types, 1)
	require.NotEmpty(t, loaded.Cloud.Credentials)
	require.Contains(t, logged(out), "Finish the Widgets plugin, and add <the services you need>.")
}

// Any AI agent finds the skill: Copilot and Codex read .agents/skills, other agents AGENTS.md, and Claude Code
// CLAUDE.md, which imports AGENTS.md. A person's own AGENTS.md and CLAUDE.md stay as they are.
func Test_WriteSkill(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, writeSkill(dir))
	skill, err := os.ReadFile(filepath.Join(dir, ".agents", "skills", "finish-plugin", "SKILL.md"))
	require.NoError(t, err)
	require.Contains(t, string(skill), "name: finish-plugin")
	agents, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	require.NoError(t, err)
	require.Contains(t, string(agents), ".agents/skills/finish-plugin/SKILL.md")
	claude, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	require.NoError(t, err)
	require.Equal(t, "@AGENTS.md\n", string(claude))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("mine\n"), 0o644))
	require.NoError(t, writeSkill(dir))
	agents, err = os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	require.NoError(t, err)
	require.Equal(t, "mine\n", string(agents))
}

// Outside a git repo, init makes the folder a repo of its own, and commits nothing. Inside one, it leaves git alone.
func Test_Init_CreatesARepo(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugin-widgets")
	out := &output.MockOutput{}
	require.NoError(t, (&InitRunner{Output: out, Name: "widgets", Dir: dir}).Run(t.Context()))
	require.DirExists(t, filepath.Join(dir, ".git"))
	require.Contains(t, logged(out), "new git repo")
	head, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "HEAD").CombinedOutput()
	require.Error(t, err, "nothing is committed: %s", head)

	inside := filepath.Join(dir, "nested", "plugin-gadgets")
	out = &output.MockOutput{}
	require.NoError(t, (&InitRunner{Output: out, Name: "gadgets", Dir: inside}).Run(t.Context()))
	require.NoDirExists(t, filepath.Join(inside, ".git"))
	require.NotContains(t, logged(out), "new git repo")
}

// With specs, init says in plain words what it worked out.
func Test_Init_Summary(t *testing.T) {
	spec := filepath.Join(t.TempDir(), "widgets.json")
	require.NoError(t, os.WriteFile(spec, []byte(widgetDiscovery), 0o644))
	out := &output.MockOutput{}
	require.NoError(t, (&InitRunner{Output: out, Name: "widgets", Dir: filepath.Join(t.TempDir(), "plugin-widgets"), Specs: []string{spec}}).Run(t.Context()))
	text := logged(out)
	for _, want := range []string{
		"Resource types: 1, with 2 fields",
		"API calls:      create, read, update and delete for each type",
		"Where they go:  a project",
		"Sign-in:        an access token",
		"Finish the Widgets plugin, and add <the services you need>.",
		"your AI agent",
	} {
		require.Contains(t, text, want)
	}
	require.NotContains(t, text, "Copilot")
}
