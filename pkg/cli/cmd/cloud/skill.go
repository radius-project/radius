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
	"os"
	"path/filepath"
)

// skill is the Copilot skill that finishes a cloud definition: it adds fixes and tests from the cloud's
// documentation, and runs rad cloud test. It is optional; the commands work without it.
//
//go:embed skill/SKILL.md
var skill []byte

// skillPath is where the skill goes in the folder, where Copilot finds a repository's skills.
var skillPath = filepath.Join(".github", "skills", "finish-cloud-definition", "SKILL.md")

// writeSkill writes the skill into the folder, replacing an earlier copy.
func writeSkill(dir string) error {
	path := filepath.Join(dir, skillPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, skill, 0o644)
}
