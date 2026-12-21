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

package gcp

import (
	"github.com/radius-project/radius/pkg/cli/cmd/credential/common"
	"github.com/radius-project/radius/pkg/cli/cmd/credential/register/gcp/key"
	"github.com/radius-project/radius/pkg/cli/cmd/credential/register/gcp/wif"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/spf13/cobra"
)

// NewCommand creates the `rad credential register gcp` command, which groups the GCP credential kinds.
func NewCommand(factory framework.Factory) *cobra.Command {
	// This command is not runnable, and thus has no runner.
	cmd := &cobra.Command{
		Use:   "gcp",
		Short: "Register (Add or update) GCP cloud provider credential for a Radius installation.",
		Long:  "Register (Add or update) GCP cloud provider credential for a Radius installation." + common.LongDescriptionBlurb,
		Example: `
# Register (Add or update) cloud provider credential for GCP with Workload Identity Federation.
rad credential register gcp wif --file ./external_account.json
# Register (Add or update) cloud provider credential for GCP with a service account key.
rad credential register gcp key --file ./key.json
`,
	}

	wif, _ := wif.NewCommand(factory)
	cmd.AddCommand(wif)

	key, _ := key.NewCommand(factory)
	cmd.AddCommand(key)

	return cmd
}
