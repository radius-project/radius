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

package commonflags

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestAddKubeContextFlagVar(t *testing.T) {
	t.Parallel()
	const deprecation = "Flag --kubecontext has been deprecated, use --context instead"
	for _, tc := range []struct {
		name           string
		args           []string
		wantContext    string
		wantDeprecated bool
	}{
		{name: "context", args: []string{"--context", "my-context"}, wantContext: "my-context"},
		{name: "shorthand", args: []string{"-c", "my-context"}, wantContext: "my-context"},
		{name: "deprecated kubecontext", args: []string{"--kubecontext", "my-context"}, wantContext: "my-context", wantDeprecated: true},
		{name: "omitted", args: []string{}, wantContext: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var kubeContext string
			var output bytes.Buffer
			cmd := &cobra.Command{Use: "test", RunE: func(*cobra.Command, []string) error { return nil }}
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			AddKubeContextFlagVar(cmd, &kubeContext)
			cmd.SetArgs(tc.args)

			require.NoError(t, cmd.Execute())
			require.Equal(t, tc.wantContext, kubeContext)
			if tc.wantDeprecated {
				require.Contains(t, output.String(), deprecation)
			} else {
				require.NotContains(t, output.String(), "deprecated")
			}
		})
	}
}

func TestAddKubeContextFlagVar_Help(t *testing.T) {
	t.Parallel()
	var kubeContext string
	cmd := &cobra.Command{Use: "test"}
	AddKubeContextFlagVar(cmd, &kubeContext)

	usage := cmd.Flags().FlagUsages()
	require.Contains(t, usage, "-c, --context string")
	require.NotContains(t, usage, "kubecontext")
	require.True(t, cmd.Flags().Lookup("kubecontext").Hidden)
}
