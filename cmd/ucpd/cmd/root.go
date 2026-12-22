/*
Copyright 2023 The Radius Authors.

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

package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	runtimelog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/rpcheck"
	"github.com/radius-project/radius/pkg/components/hosting"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/server"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

var rootCmd = &cobra.Command{
	Use:   "ucpd",
	Short: "UCP server",
	Long:  `Server process for the Universal Control Plane (UCP).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		configFilePath := cmd.Flag("config-file").Value.String()

		bs, err := os.ReadFile(configFilePath)
		if err != nil {
			return fmt.Errorf("failed to read configuration file: %w", err)
		}

		config, err := ucp.LoadConfig(bs)
		if err != nil {
			return fmt.Errorf("failed to parse configuration file: %w", err)
		}
		if err := ucp.ValidateProviderRevocation(config); err != nil {
			return fmt.Errorf("invalid configuration file: %w", err)
		}

		// The logger must be in the context before NewOptions, which logs the
		// execution mode fence token an operator needs to resume enforce mode.
		logger, flush, err := ucplog.NewLogger(ucplog.LoggerName, &config.Logging)
		if err != nil {
			return err
		}
		defer flush()

		authz.LogMode(logger, config.Authorization)
		authz.SetProcessOptions(config.Authorization)
		// UCP's async worker claims operations as "ucp"; its own tracked-resource work needs no record.
		rpcheck.SetSelf("ucp")

		// Must set the logger before using controller-runtime.
		runtimelog.SetLogger(logger)

		ctx := logr.NewContext(cmd.Context(), logger)
		options, err := ucp.NewOptions(ctx, config)
		if err != nil {
			return fmt.Errorf("failed to create server options: %w", err)
		}

		host, err := server.NewServer(ctx, options)
		if err != nil {
			return err
		}

		return hosting.RunWithInterrupts(ctx, host)
	},
}

func init() {
	// Let users override the configuration via `--config-file`.
	rootCmd.Flags().String("config-file", fmt.Sprintf("ucp-%s.yaml", hostoptions.Environment()), "The service configuration file.")
}

func Execute() {
	cobra.CheckErr(rootCmd.ExecuteContext(context.Background()))
}
