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

// Package cloud is rad cloud: the commands that add a cloud to Radius with a plugin, without changing Radius. A
// plugin runs in its own pod and makes the cloud's API calls; its repo holds the cloud's API specs, field rules, and
// examples, and Go code only for types that need it.
//
//	rad cloud init gcp --spec <url>         # fill in the plugin's repo from the cloud's API specs
//	rad cloud test                          # test it against a fake that replays the repo's examples
//	rad cloud publish <image>               # build the plugin's image and push it
//	rad cloud install <image>               # run the plugin, and add its types to Radius and Bicep
package cloud

import (
	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/framework"
)

// NewCommand creates the rad cloud command group.
func NewCommand(factory framework.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cloud",
		Short: "Add a cloud to Radius with a plugin",
		Long: `Add a cloud to Radius with a plugin. A plugin runs in its own pod and makes the cloud's API calls for Radius.
Its repo holds the cloud's API specs, the field rules they leave out, and example requests and replies from the cloud's
documentation, plus Go code only for types that files can't describe.`,
	}
	initCmd, _ := NewInitCommand(factory)
	testCmd, _ := NewTestCommand(factory)
	publishCmd, _ := NewPublishCommand(factory)
	installCmd, _ := NewInstallCommand(factory)
	cmd.AddCommand(initCmd, testCmd, publishCmd, installCmd)
	return cmd
}
