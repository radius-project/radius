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

package helm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/test/k8sutil"
)

func Test_QuoteFlagValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value string
		want  string
	}{
		{
			value: "contour.extraArgs={--disable-feature=tlsroutes,--disable-feature=tcproutes}",
			want:  `"contour.extraArgs={--disable-feature=tlsroutes,--disable-feature=tcproutes}"`,
		},
		{
			value: "envoy.service.annotations.example=it's here",
			want:  `"envoy.service.annotations.example=it's here"`,
		},
		// bash keeps a backslash inside double quotes unless a $, `, ", \, or newline follows it.
		{value: `C:\charts\contour`, want: `"C:\charts\contour"`},
		{value: `contour.extraArgs={--root-namespaces=a\,b}`, want: `"contour.extraArgs={--root-namespaces=a\,b}"`},
		{value: "key=$HOME", want: `'key=$HOME'`},
		{value: "key=`date`", want: "'key=`date`'"},
		{value: `key="quoted"`, want: `'key="quoted"'`},
		{value: "key=hello!", want: `'key=hello!'`},
		{value: "key=two\nlines", want: "'key=two\nlines'"},
		// bash turns \\ into \ inside double quotes, and a trailing \ would escape the closing quote.
		{value: `contour.extraArgs={--a=x\,y,--b=\\}`, want: `'contour.extraArgs={--a=x\,y,--b=\\}'`},
		{value: `C:\charts\`, want: `'C:\charts\'`},
		{value: `key=it's $1`, want: `'key=it'\''s $1'`},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Parallel()

			quoted := QuoteFlagValue(tt.value)
			require.Equal(t, tt.want, quoted)
			require.Equal(t, tt.value, unquoteFlagValue(t, quoted), "a shell must read the quoted value back unchanged")
		})
	}
}

// Test_clusterCommands verifies that the kubectl and helm commands that Radius suggests act on the cluster of the
// Kubernetes context that Radius checked, not on the current context of the kubeconfig.
func Test_clusterCommands(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		kubeContext string
		namespace   string
		wantKubectl string
		wantHelm    string
	}{
		{
			name:        "current context",
			namespace:   "radius-system",
			wantKubectl: "kubectl -n radius-system history",
			wantHelm:    "helm -n radius-system history",
		},
		{
			name:        "context",
			kubeContext: "k3d-radius-demo",
			namespace:   "radius-system",
			wantKubectl: `kubectl --context "k3d-radius-demo" -n radius-system history`,
			wantHelm:    `helm --kube-context "k3d-radius-demo" -n radius-system history`,
		},
		{
			name:        "context of an EKS cluster",
			kubeContext: "arn:aws:eks:us-west-2:123456789012:cluster/radius demo",
			namespace:   "radius-system",
			wantKubectl: `kubectl --context "arn:aws:eks:us-west-2:123456789012:cluster/radius demo" -n radius-system history`,
			wantHelm:    `helm --kube-context "arn:aws:eks:us-west-2:123456789012:cluster/radius demo" -n radius-system history`,
		},
		{
			name:        "context that needs single quotes",
			kubeContext: "it's $prod",
			namespace:   "radius-system",
			wantKubectl: `kubectl --context 'it'\''s $prod' -n radius-system history`,
			wantHelm:    `helm --kube-context 'it'\''s $prod' -n radius-system history`,
		},
		{
			name:        "cluster-scoped resources",
			kubeContext: "k3d-radius-demo",
			wantKubectl: `kubectl --context "k3d-radius-demo" history`,
			wantHelm:    `helm --kube-context "k3d-radius-demo" history`,
		},
		{
			name:        "cluster-scoped resources of the current context",
			wantKubectl: "kubectl history",
			wantHelm:    "helm history",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.wantKubectl, kubectlCommand(tt.kubeContext, tt.namespace, "history"))
			require.Equal(t, tt.wantHelm, helmCommand(tt.kubeContext, tt.namespace, "history"))
		})
	}
}

// unquoteFlagValue reads a value that QuoteFlagValue quoted the way bash does.
func unquoteFlagValue(t *testing.T, quoted string) string {
	t.Helper()

	if len(quoted) >= 2 && quoted[0] == '"' && quoted[len(quoted)-1] == '"' {
		inner := quoted[1 : len(quoted)-1]
		// QuoteFlagValue uses double quotes only for values in which bash expands nothing.
		require.NotContains(t, inner, "$")
		require.NotContains(t, inner, "`")
		require.NotContains(t, inner, "!")
		var value strings.Builder
		for i := 0; i < len(inner); i++ {
			// Inside double quotes, bash removes a backslash only before $, `, ", \, or a newline.
			if inner[i] == '\\' {
				require.Less(t, i+1, len(inner), "a trailing backslash escapes the closing quote: %s", quoted)
				require.NotContains(t, "$`\"\\\n", string(inner[i+1]), "bash would remove the backslash in %s", quoted)
			}
			require.NotEqual(t, byte('"'), inner[i], "%s ends the double quotes early", quoted)
			value.WriteByte(inner[i])
		}
		return value.String()
	}

	var value []byte
	quotedPart := false
	for i := 0; i < len(quoted); i++ {
		switch {
		case quoted[i] == '\'':
			quotedPart = !quotedPart
		case !quotedPart && quoted[i] == '\\' && i+1 < len(quoted):
			i++
			value = append(value, quoted[i])
		case !quotedPart:
			t.Fatalf("%q has an unquoted character that a shell could change", quoted)
		default:
			value = append(value, quoted[i])
		}
	}
	require.False(t, quotedPart, "%q has an unterminated quote", quoted)

	return string(value)
}

func Test_BootstrapPendingError(t *testing.T) {
	t.Parallel()

	named := BootstrapPendingError("prod$ctx", RadiusSystemNamespace)
	require.ErrorIs(t, named, ErrBootstrapPending)
	require.ErrorContains(t, named, `HELM_DRIVER=secret helm --kube-context 'prod$ctx' -n radius-system status radius`)
	require.ErrorContains(t, named, `kubectl --context 'prod$ctx' -n radius-system get lease radius-identity-operation -o yaml`)
	require.ErrorContains(t, named, `--reinstall and --kubecontext 'prod$ctx' after resolving`)

	unnamed := BootstrapPendingError("", RadiusSystemNamespace)
	require.ErrorIs(t, unnamed, ErrBootstrapPending)
	require.ErrorContains(t, unnamed, unnamedContextWarning)
	require.NotContains(t, unnamed.Error(), "--kubecontext")
}

// rad install passes the placeholder that ResolveKubeContext returns for a kubeconfig without a current context.
func Test_BootstrapPendingError_ResolvedUnnamedContext(t *testing.T) {
	configPath := k8sutil.IsolateKubeconfig(t)
	k8sutil.WriteKubeconfig(t, configPath, "", map[string]string{"other": "https://other.example.test"})
	resolved, err := clikubernetes.ResolveKubeContext("")
	require.NoError(t, err)
	require.NotEmpty(t, resolved)

	err = BootstrapPendingError(resolved, RadiusSystemNamespace)
	require.ErrorIs(t, err, ErrBootstrapPending)
	require.ErrorContains(t, err, unnamedContextWarning)
	require.NotContains(t, err.Error(), "--kubecontext")
	require.NotContains(t, err.Error(), "\x00")
}
