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
	_ "embed"
	"errors"
	"os"
	"path/filepath"
)

// skill is the AI agent skill that finishes a plugin's repo: it adds fixes and tests from the cloud's documentation,
// and runs rad cloud test. It is optional; the commands work without it.
//
//go:embed skill/SKILL.md
var skill []byte

// skillPath is where the skill goes in the folder. GitHub Copilot and OpenAI Codex find a repository's skills in
// .agents/skills.
var skillPath = filepath.Join(".agents", "skills", "finish-plugin", "SKILL.md")

// agentsMD points other AI agents to the skill, and claudeMD points Claude Code to AGENTS.md with an import, so the
// skill has one copy.
const (
	agentsMD = `# Agent instructions

This folder is a Radius plugin's repo. To finish the plugin, or add a service to it, follow
.agents/skills/finish-plugin/SKILL.md.
`
	claudeMD = "@AGENTS.md\n"
)

// writeSkill writes the skill into the folder, replacing an earlier copy, and AGENTS.md and CLAUDE.md unless the folder
// has its own.
func writeSkill(dir string) error {
	path := filepath.Join(dir, skillPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, skill, 0o644); err != nil {
		return err
	}
	for name, content := range map[string]string{"AGENTS.md": agentsMD, "CLAUDE.md": claudeMD} {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.WriteString(content)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}
