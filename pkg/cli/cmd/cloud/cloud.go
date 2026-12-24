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

// Package cloud is rad cloud: the commands a contributor uses to add a cloud to Radius without changing Radius, and
// an operator uses to install it.
//
//	rad cloud init stackit       # scaffold a provider repository
//	rad cloud generate           # build types/ and bicep/ from OpenAPI
//	rad cloud test               # run the conformance suite against the fake
//	rad cloud install . --image  # deploy the provider and register its plane
//	rad cloud credential register stackit --kind serviceAccountKey --file key=sa.json
package cloud

import (
	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/framework"
)

// NewCommand creates the rad cloud command group.
func NewCommand(factory framework.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cloud",
		Short: "Add a cloud to Radius with a cloud provider plugin",
		Long: `Add a cloud to Radius with a cloud provider plugin.

A cloud provider is a separate process that translates Radius's calls to one cloud's API. Radius keeps the state and
safety rules: records, ownership, recovery, and comparison. A provider is a manifest (cloud.yaml), type schemas generated
from the cloud's OpenAPI documents, and hooks for the few types the generic REST handler can't serve alone.`,
	}
	initCmd, _ := NewInitCommand(factory)
	generateCmd, _ := NewGenerateCommand(factory)
	testCmd, _ := NewTestCommand(factory)
	installCmd, _ := NewInstallCommand(factory)
	credentialCmd := &cobra.Command{Use: "credential", Short: "Manage the credentials of a cloud provider's plane"}
	registerCmd, _ := NewCredentialRegisterCommand(factory)
	credentialCmd.AddCommand(registerCmd)
	cmd.AddCommand(initCmd, generateCmd, testCmd, installCmd, credentialCmd)
	return cmd
}
