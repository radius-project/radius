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

// Package cloud is rad cloud: the commands that add a cloud to Radius from a cloud definition, a folder of files,
// without changing Radius.
//
//	rad cloud init gcp --spec <url>   # fill in the folder from the cloud's API specs
//	rad cloud test --dir gcp          # test it against a fake that replays the folder's examples
//	rad cloud install ./gcp           # add it to Radius, and create its Bicep extension
package cloud

import (
	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/framework"
)

// NewCommand creates the rad cloud command group.
func NewCommand(factory framework.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cloud",
		Short: "Add a cloud to Radius from a folder of files",
		Long: `Add a cloud to Radius from a cloud definition: a folder with the cloud's API specs, the field rules they leave
out, and example requests and replies from the cloud's documentation. Radius reads the folder and calls the cloud's
REST API itself; the folder holds no code.`,
	}
	initCmd, _ := NewInitCommand(factory)
	testCmd, _ := NewTestCommand(factory)
	installCmd, _ := NewInstallCommand(factory)
	cmd.AddCommand(initCmd, testCmd, installCmd)
	return cmd
}
