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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cli/output"
)

// fakeGH puts a gh on PATH that logs each call and answers as the test says, and gives git an identity, so no test
// reaches GitHub or uses the person's git settings.
func fakeGH(t *testing.T, answers map[string]string) string {
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\ncase \"$*\" in\n"
	for prefix, answer := range answers {
		code, out, _ := strings.Cut(answer, ":")
		script += "  \"" + prefix + "\"*) printf '%s\\n' '" + out + "'; exit " + code + " ;;\n"
	}
	script += "esac\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755))
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+filepath.Dir(git))
	config := filepath.Join(bin, "gitconfig")
	require.NoError(t, os.WriteFile(config, []byte("[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return log
}

func calls(t *testing.T, log string) string {
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return string(data)
}

var signedIn = map[string]string{
	"auth status":                   "0:",
	"api user --jq .login":          "0:me",
	"repo view me/plugin-widgets":   "1:GraphQL: Could not resolve to a Repository with the name 'me/plugin-widgets'.",
	"repo view acme/plugin-widgets": "1:GraphQL: Could not resolve to a Repository with the name 'acme/plugin-widgets'.",
}

func Test_Init_Org_CreatesAPrivateRepo(t *testing.T) {
	log := fakeGH(t, signedIn)
	dir := filepath.Join(t.TempDir(), "plugin-widgets")
	out := &output.MockOutput{}
	require.NoError(t, (&InitRunner{Output: out, Name: "widgets", Dir: dir, Org: "me"}).Run(t.Context()))

	gh := calls(t, log)
	require.Contains(t, gh, "repo create me/plugin-widgets --private --source "+dir+" --remote origin --push")
	require.NotContains(t, gh, "--public")
	commit, err := exec.Command("git", "-C", dir, "log", "--format=%s", "-1").Output()
	require.NoError(t, err)
	require.Contains(t, string(commit), "rad cloud init")
	tracked, err := exec.Command("git", "-C", dir, "ls-files").Output()
	require.NoError(t, err)
	require.Contains(t, string(tracked), "cloud.yaml")
	require.Contains(t, string(tracked), "AGENTS.md")
	require.Contains(t, logged(out), "github.com/me/plugin-widgets")
}

// Nothing is written until the sign-in, the org, and the repo name check out.
func Test_Init_Org_ChecksFirst(t *testing.T) {
	member := map[string]string{
		"auth status":                     "0:",
		"api user --jq .login":            "0:me",
		"api orgs/acme --jq .login":       "0:acme",
		"api user/memberships/orgs/acme":  "0:active member",
		"api orgs/acme --jq .members_can": "0:false",
	}
	for _, tt := range []struct {
		name    string
		answers map[string]string
		want    string
	}{
		{"not signed in", map[string]string{"auth status": "1:You are not logged into any GitHub hosts."}, "gh isn't signed in"},
		{"the repo exists", map[string]string{"auth status": "0:", "api user --jq .login": "0:me", "repo view me/plugin-widgets": "0:{}"}, "me/plugin-widgets already exists"},
		{"no such org", map[string]string{"auth status": "0:", "api user --jq .login": "0:me", "api orgs/acme": "1:Not Found"}, "no organization acme"},
		{"members can't create repos", member, "acme doesn't let its members create private repos"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := fakeGH(t, tt.answers)
			org := "me"
			if strings.Contains(tt.name, "org") || strings.Contains(tt.name, "members") {
				org = "acme"
			}
			dir := filepath.Join(t.TempDir(), "plugin-widgets")
			err := (&InitRunner{Output: &output.MockOutput{}, Name: "widgets", Dir: dir, Org: org}).Run(t.Context())
			require.ErrorContains(t, err, tt.want)
			require.NoDirExists(t, dir)
			require.NotContains(t, calls(t, log), "repo create")
		})
	}

	t.Run("gh isn't installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		dir := filepath.Join(t.TempDir(), "plugin-widgets")
		err := (&InitRunner{Output: &output.MockOutput{}, Name: "widgets", Dir: dir, Org: "me"}).Run(t.Context())
		require.ErrorContains(t, err, "needs the GitHub CLI")
		require.NoDirExists(t, dir)
	})
}

// Running init again in the plugin's folder never makes a second repo or pushes.
func Test_Init_Org_NotAgain(t *testing.T) {
	log := fakeGH(t, signedIn)
	dir := filepath.Join(t.TempDir(), "plugin-widgets")
	require.NoError(t, (&InitRunner{Output: &output.MockOutput{}, Name: "widgets", Dir: dir}).Run(t.Context()))
	err := (&InitRunner{Output: &output.MockOutput{}, Name: "widgets", Dir: dir, Org: "me"}).Run(t.Context())
	require.ErrorContains(t, err, "already a plugin's folder")
	require.NotContains(t, calls(t, log), "repo create")

	out := &output.MockOutput{}
	require.NoError(t, (&InitRunner{Output: out, Name: "widgets", Dir: dir}).Run(t.Context()))
	require.NotContains(t, logged(out), "new git repo")
	require.NotContains(t, calls(t, log), "repo create")
}

// A commit that fails leaves the files, creates nothing on GitHub, and says what's left.
func Test_Init_Org_CommitFails(t *testing.T) {
	log := fakeGH(t, signedIn)
	// No identity, and git may not guess one.
	config := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(config, []byte("[user]\n\tuseConfigOnly = true\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("EMAIL", "")
	dir := filepath.Join(t.TempDir(), "plugin-widgets")
	out := &output.MockOutput{}
	err := (&InitRunner{Output: out, Name: "widgets", Dir: dir, Org: "me"}).Run(t.Context())
	require.ErrorContains(t, err, "didn't commit")
	require.FileExists(t, filepath.Join(dir, "cloud.yaml"))
	require.NotContains(t, calls(t, log), "repo create")
	require.Contains(t, err.Error(), "gh repo create me/plugin-widgets --private")
}

// publish links the image to the plugin's GitHub repo, from the folder's origin, unless --label says otherwise.
func Test_GitHubSource(t *testing.T) {
	fakeGH(t, nil)
	dir := t.TempDir()
	require.Equal(t, "", gitHubSource(t.Context(), dir))
	_, err := run(t.Context(), "git", "init", "--quiet", dir)
	require.NoError(t, err)
	for remote, want := range map[string]string{
		"https://github.com/contoso/plugin-widgets.git": "https://github.com/contoso/plugin-widgets",
		"git@github.com:contoso/plugin-widgets.git":     "https://github.com/contoso/plugin-widgets",
		"https://gitlab.com/contoso/plugin-widgets.git": "",
	} {
		_, _ = run(t.Context(), "git", "-C", dir, "remote", "remove", "origin")
		_, err := run(t.Context(), "git", "-C", dir, "remote", "add", "origin", remote)
		require.NoError(t, err)
		require.Equal(t, want, gitHubSource(t.Context(), dir), remote)
	}
}
