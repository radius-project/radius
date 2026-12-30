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

// Package build builds plugin binaries with the Go toolchain, against the Radius module of the version rad was built
// from: a plugin with Go code in code/, whose repo gets a go.mod if it has none, and the plugin binary of a plugin with
// only files, when no plugin base image is given.
package build

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"

	"github.com/radius-project/radius/pkg/version"
)

// CodeDir is the folder of a plugin's Go code.
const CodeDir = "code"

// HasCode reports whether the plugin's repo has Go code.
func HasCode(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, CodeDir, "*.go"))
	return len(files) > 0
}

const (
	// RadiusModule is the Radius Go module.
	RadiusModule = "github.com/radius-project/radius"

	// EnvRadiusVersion, when set, is the version of the Radius module plugins build against, such as v0.63.0 or a
	// commit. EnvRadiusDir, when set, builds against a Radius checkout instead, for developing Radius itself.
	EnvRadiusVersion = "RADIUS_PLUGIN_RADIUS_VERSION"
	EnvRadiusDir     = "RADIUS_PLUGIN_RADIUS_DIR"
)

var releasePattern = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// RadiusVersion returns the version of the Radius module a plugin builds against, so it speaks rad's protocol: the
// release of a release build of rad, or else the commit rad was built from.
func RadiusVersion() (string, error) {
	if v := os.Getenv(EnvRadiusVersion); v != "" {
		return v, nil
	}
	if releasePattern.MatchString(version.Release()) {
		return "v" + version.Release(), nil
	}
	if c := version.Commit(); c != "" && c != "unknown" {
		return c, nil
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		revision, modified := "", false
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
		if revision != "" && !modified {
			return revision, nil
		}
	}
	return "", fmt.Errorf("this rad doesn't say which Radius version it is, so it can't build a plugin. Set %s to a Radius release or commit", EnvRadiusVersion)
}

// EnsureModule gives a plugin's repo a go.mod when it has none: the module plugin-<name>, which requires the Radius
// module at RadiusVersion. A contributor never edits Radius, only the plugin's code/.
func EnsureModule(ctx context.Context, dir string, name string) error {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
		return nil
	}
	return writeModule(ctx, dir, "plugin-"+name)
}

func writeModule(ctx context.Context, dir string, module string) error {
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n\ngo 1.25\n"), 0o644); err != nil {
		return err
	}
	if local := os.Getenv(EnvRadiusDir); local != "" {
		abs, err := filepath.Abs(local)
		if err != nil {
			return err
		}
		if err := goCommand(ctx, dir, "mod", "edit", "-require="+RadiusModule+"@v0.0.0", "-replace="+RadiusModule+"="+abs); err != nil {
			return err
		}
	} else {
		v, err := RadiusVersion()
		if err != nil {
			return err
		}
		if err := goCommand(ctx, dir, "get", RadiusModule+"@"+v); err != nil {
			return err
		}
	}
	return goCommand(ctx, dir, "mod", "tidy")
}

func goCommand(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	output, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("building a plugin needs the Go toolchain: install it from https://go.dev/dl")
		}
		return fmt.Errorf("go %s failed: %w\n%s", strings.Join(args, " "), err, output)
	}
	return nil
}

// Generic builds the plugin binary of a plugin with only files, cmd/plugin of rad's Radius version, for goos and
// goarch into out.
func Generic(ctx context.Context, goos string, goarch string, out string) error {
	dir, err := os.MkdirTemp("", "rad-plugin-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// main.go comes first: the module's go mod tidy would otherwise drop the Radius version it pins.
	main := "package main\n\nimport \"" + RadiusModule + "/pkg/plugin/server\"\n\nfunc main() {\n\tserver.Main()\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(main), 0o644); err != nil {
		return err
	}
	if err := writeModule(ctx, dir, "radius-plugin"); err != nil {
		return err
	}
	absOut, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", absOut, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to build the plugin: %w\n%s", err, output)
	}
	return nil
}

// Binary builds the plugin's binary for goos and goarch into out. The repo is a Go module whose code/ package
// registers its handlers with server.Register in init functions; Binary writes a main package that imports it, and
// builds that with the Go toolchain. A repo with no go.mod gets one (EnsureModule).
func Binary(ctx context.Context, dir string, name string, goos string, goarch string, out string) error {
	if err := EnsureModule(ctx, dir, name); err != nil {
		return err
	}
	module, err := modulePath(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	// A folder of its own, so several builds can run at once.
	mainDir, err := os.MkdirTemp(dir, ".plugin-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(mainDir)
	main := fmt.Sprintf(`// Code generated by rad cloud. DO NOT EDIT.

package main

import (
	_ %q

	"github.com/radius-project/radius/pkg/plugin/server"
)

func main() {
	server.Main()
}
`, module+"/"+CodeDir)
	if err := os.WriteFile(filepath.Join(mainDir, "main.go"), []byte(main), 0o644); err != nil {
		return err
	}
	absOut, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	build := func() ([]byte, error) {
		cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", absOut, "./"+filepath.Base(mainDir))
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
		return cmd.CombinedOutput()
	}
	// Tidying writes go.mod, so it runs only when the build needs it, and builds that run at once leave the file alone.
	output, err := build()
	if err != nil {
		if tidyErr := goCommand(ctx, dir, "mod", "tidy"); tidyErr != nil {
			return tidyErr
		}
		output, err = build()
	}
	if err != nil {
		return fmt.Errorf("failed to build the plugin's Go code: %w\n%s", err, output)
	}
	return nil
}

func modulePath(goMod string) (string, error) {
	f, err := os.Open(goMod)
	if err != nil {
		return "", fmt.Errorf("a plugin with Go code needs a go.mod at the repo's root: %w", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`), nil
		}
	}
	return "", fmt.Errorf("%s has no module line", goMod)
}
