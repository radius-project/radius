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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/plugin/folder"
)

// insideGitRepo reports whether dir, which may not exist yet, is in a git repo.
func insideGitRepo(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for {
		// A worktree's .git is a file.
		if _, err := os.Stat(filepath.Join(abs, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return false
		}
		abs = parent
	}
}

// repoName is the name of the plugin's repo on GitHub.
func (r *InitRunner) repoName() string { return r.Org + "/plugin-" + r.Name }

// createCommand is the command that creates the plugin's repo on GitHub from the folder and pushes it.
func (r *InitRunner) createCommand(org string) string {
	return fmt.Sprintf("gh repo create %s/plugin-%s --private --source %s --remote origin --push", org, r.Name, r.Dir)
}

// run runs a command and returns its output, or an error with the first line it printed.
func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String() + "\n" + stdout.String())
		message, _, _ = strings.Cut(message, "\n")
		if message == "" {
			message = err.Error()
		}
		return "", errors.New(message)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// checkRepo checks, before init writes anything, that it can make the plugin's repo: with --org, that gh is signed in,
// can create a private repo in the org, and that the repo doesn't exist yet. A folder that is already a plugin's, or
// is in another repo, never gets a new one.
func (r *InitRunner) checkRepo(ctx context.Context) error {
	r.newRepo = !insideGitRepo(r.Dir)
	if r.Org == "" {
		return nil
	}
	if _, err := folder.Load(r.Dir); err == nil {
		return clierrors.Message("%s is already a plugin's folder, so init doesn't create a repo for it again. Run init without --org to update it.", r.Dir)
	}
	if !r.newRepo {
		return clierrors.Message("%s is in a git repo already, so init doesn't create another one. Run init without --org, or in a folder outside that repo.", r.Dir)
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return clierrors.Message("--org needs the GitHub CLI, gh, which isn't installed: see https://cli.github.com.")
	}
	if _, err := run(ctx, "gh", "auth", "status"); err != nil {
		return clierrors.Message("--org uses your GitHub sign-in through gh, and gh isn't signed in: run gh auth login.")
	}
	login, err := run(ctx, "gh", "api", "user", "--jq", ".login")
	if err != nil {
		return clierrors.Message("Couldn't read your GitHub account through gh: %s.", err.Error())
	}
	if !strings.EqualFold(login, r.Org) {
		if _, err := run(ctx, "gh", "api", "orgs/"+r.Org, "--jq", ".login"); err != nil {
			return clierrors.Message("GitHub has no organization %s that your account %s can see.", r.Org, login)
		}
		membership, err := run(ctx, "gh", "api", "user/memberships/orgs/"+r.Org, "--jq", `.state + " " + .role`)
		if err != nil || !strings.HasPrefix(membership, "active ") {
			return clierrors.Message("Your account %s isn't a member of %s on GitHub, or gh can't read your membership, so init can't create a repo there.", login, r.Org)
		}
		if membership != "active admin" {
			allowed, err := run(ctx, "gh", "api", "orgs/"+r.Org, "--jq", ".members_can_create_private_repositories")
			if err != nil || allowed != "true" {
				return clierrors.Message("%s doesn't let its members create private repos, so init can't create %s. Ask an owner of %s to create it.", r.Org, r.repoName(), r.Org)
			}
		}
	}
	if _, err := run(ctx, "gh", "repo", "view", r.repoName(), "--json", "name"); err == nil {
		return clierrors.Message("%s already exists on GitHub, and init doesn't touch it. Choose another --org, or run init without --org.", r.repoName())
	} else if !strings.Contains(err.Error(), "Could not resolve") {
		return clierrors.Message("Couldn't check whether %s exists on GitHub: %s.", r.repoName(), err.Error())
	}
	return nil
}

// setUpRepo makes a new folder a git repo, and with --org commits what init wrote, creates the private repo on GitHub,
// and pushes. The commit uses the person's own git identity and signing settings. A step that fails leaves the files,
// and the error says what's left to do.
func (r *InitRunner) setUpRepo(ctx context.Context, displayName string) error {
	if !r.newRepo {
		return nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		r.Output.LogInfo("\ngit isn't installed, so %s isn't a git repo yet.", r.Dir)
		return nil
	}
	if _, err := run(ctx, "git", "init", "--quiet", r.Dir); err != nil {
		return clierrors.Message("Wrote the plugin's files to %s, but git init failed: %s.", r.Dir, err.Error())
	}
	if r.Org == "" {
		r.Output.LogInfo("\nCreated a new git repo for the plugin in %s. It's only on this machine: nothing is committed or pushed. Commit it, then push it to your own account or your company's, such as with:\n\n  %s", r.Dir, r.createCommand("<org>"))
		return nil
	}
	if _, err := run(ctx, "git", "-C", r.Dir, "add", "--all"); err != nil {
		return clierrors.Message("Wrote the plugin's files to %s and created a git repo there, but git add failed: %s. Commit the files, then run: %s", r.Dir, err.Error(), r.createCommand(r.Org))
	}
	message := fmt.Sprintf("Start the %s plugin with rad cloud init", displayName)
	if _, err := run(ctx, "git", "-C", r.Dir, "commit", "--quiet", "--message", message); err != nil {
		return clierrors.Message("Wrote the plugin's files to %s and created a git repo there, but didn't commit them: %s. Fix that, commit the files, then run: %s", r.Dir, err.Error(), r.createCommand(r.Org))
	}
	if _, err := run(ctx, "gh", "repo", "create", r.repoName(), "--private", "--source", r.Dir, "--remote", "origin", "--push"); err != nil {
		return clierrors.Message("Committed the plugin's files in %s, but creating or pushing %s on GitHub failed: %s. Check whether it exists, then create it with: %s, or push with: git -C %s push -u origin HEAD", r.Dir, r.repoName(), err.Error(), r.createCommand(r.Org), r.Dir)
	}
	r.Output.LogInfo("\nCreated https://github.com/%s, a private repo, and pushed the first commit. Your AI agent doesn't commit or push unless you ask it to.", r.repoName())
	return nil
}

// gitHubSource returns the GitHub repo that the folder's origin remote names, such as
// https://github.com/contoso/plugin-gcp, or "" for none.
func gitHubSource(ctx context.Context, dir string) string {
	origin, err := run(ctx, "git", "-C", dir, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	path := ""
	switch {
	case strings.HasPrefix(origin, "https://github.com/"):
		path = strings.TrimPrefix(origin, "https://github.com/")
	case strings.HasPrefix(origin, "git@github.com:"):
		path = strings.TrimPrefix(origin, "git@github.com:")
	default:
		return ""
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	if strings.Count(path, "/") != 1 {
		return ""
	}
	return "https://github.com/" + path
}
