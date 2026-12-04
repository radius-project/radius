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

package upgrade

// InitialContract returns the compatibility contract that ships with this build. It lists only
// transitions that have written evidence. A release that is not listed is an unknown source, and
// the planner reports that. Add a transition only with its evidence, and never infer one from
// version numbers.
func InitialContract() *Contract {
	return &Contract{
		SchemaVersion: ContractSchemaVersion,
		Transitions: []Transition{
			{
				Source:     "0.62.0",
				Target:     "0.63.0",
				Reason:     "The target starts the SHA-256 data migration. Releases 0.60 and later can read migrated data, so management writes can continue during the migration.",
				WriteMode:  WriteModeOnline,
				Completion: []string{"sha256-migration"},
				Recovery: Recovery{
					ForwardOnly: false,
					Notes:       "A Helm rollback to a release from 0.60 to 0.62 keeps migrated data readable.",
				},
				Evidence: []Evidence{
					{Kind: EvidenceDesignAnalysis, Reference: "eng/design-notes/security/2026-06-sha1-to-sha256-migration.md"},
					{Kind: EvidenceDevelopmentTest, Reference: "test/functional-portable/upgrade/rad_upgrade_kubernetes_test.go"},
				},
			},
		},
	}
}
