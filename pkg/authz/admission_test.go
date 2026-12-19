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

package authz

import (
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"go.yaml.in/yaml/v3"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
)

func Test_Options_AdmitNamespace(t *testing.T) {
	tests := []struct {
		name          string
		opts          Options
		namespace     string
		wantCode      string
		wantRule      string
		wantWouldDeny bool
	}{
		{name: "off", opts: Options{}, namespace: "radius-system"},
		{name: "off system namespace", opts: Options{}, namespace: "kube-system"},
		{name: "dryRun system namespace", opts: Options{Mode: ModeDryRun}, namespace: "kube-system", wantRule: RuleSystemNamespace, wantWouldDeny: true},
		{name: "enforce kube-system", opts: Options{Mode: ModeEnforce}, namespace: "kube-system", wantCode: v1.CodeAdmissionPolicyDenied, wantRule: RuleSystemNamespace},
		{name: "enforce kube-public", opts: Options{Mode: ModeEnforce}, namespace: "kube-public", wantCode: v1.CodeAdmissionPolicyDenied, wantRule: RuleSystemNamespace},
		{name: "enforce kube-node-lease case-insensitive", opts: Options{Mode: ModeEnforce}, namespace: "Kube-Node-Lease", wantCode: v1.CodeAdmissionPolicyDenied, wantRule: RuleSystemNamespace},
		{name: "enforce system namespace on distinct cluster", opts: Options{Mode: ModeEnforce, TargetClusterIsDistinct: true}, namespace: "kube-system", wantCode: v1.CodeAdmissionPolicyDenied, wantRule: RuleSystemNamespace},
		{name: "enforce kube-prefixed application namespace", opts: Options{Mode: ModeEnforce}, namespace: "kube-apps"},
		{name: "dryRun default namespace", opts: Options{Mode: ModeDryRun}, namespace: "radius-system", wantWouldDeny: true},
		{name: "dryRun other namespace", opts: Options{Mode: ModeDryRun}, namespace: "default"},
		{name: "enforce default namespace", opts: Options{Mode: ModeEnforce}, namespace: "radius-system", wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "enforce case-insensitive", opts: Options{Mode: ModeEnforce}, namespace: "Radius-System", wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "enforce configured namespace", opts: Options{Mode: ModeEnforce, ControlPlaneNamespace: "radius"}, namespace: "radius", wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "enforce default not control plane when configured", opts: Options{Mode: ModeEnforce, ControlPlaneNamespace: "radius"}, namespace: "radius-system"},
		{name: "enforce other namespace", opts: Options{Mode: ModeEnforce}, namespace: "default"},
		{name: "dryRun distinct cluster", opts: Options{Mode: ModeDryRun, TargetClusterIsDistinct: true}, namespace: "radius-system"},
		{name: "enforce distinct cluster", opts: Options{Mode: ModeEnforce, TargetClusterIsDistinct: true}, namespace: "radius-system"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			ctx := logr.NewContext(t.Context(), zapr.NewLogger(zap.New(core)))

			wantRule := tt.wantRule
			if wantRule == "" {
				wantRule = RuleControlPlaneNamespace
			}
			err := tt.opts.AdmitNamespace(ctx, "Applications.Core/environments/write", "/env", tt.namespace)
			if tt.wantCode != "" {
				denied, ok := errors.AsType[*DeniedError](err)
				require.True(t, ok, "expected a denial, got %v", err)
				require.Equal(t, tt.wantCode, denied.Code)
				require.Equal(t, wantRule, denied.Rule)
				require.Equal(t, 1, logs.FilterField(zap.Bool(LogFieldDenied, true)).FilterField(zap.String(LogFieldRule, wantRule)).Len())
				return
			}

			require.NoError(t, err)
			wouldDeny := logs.FilterField(zap.Bool(LogFieldWouldDeny, true)).FilterField(zap.String(LogFieldRule, wantRule))
			require.Equal(t, tt.wantWouldDeny, wouldDeny.Len() == 1)
			if tt.opts.Mode == ModeOff {
				require.Zero(t, logs.Len())
			}
		})
	}
}

func Test_Options_AdmitSecretReference(t *testing.T) {
	secrets := []string{"ucp-cert", "database-secret"}
	tests := []struct {
		name          string
		opts          Options
		namespace     string
		secret        string
		wantRule      string
		wantDenied    bool
		wantWouldDeny bool
	}{
		{name: "off protected secret", opts: Options{ControlPlaneSecrets: secrets}, namespace: "radius-system", secret: "ucp-cert"},
		{name: "dryRun protected secret", opts: Options{Mode: ModeDryRun, ControlPlaneSecrets: secrets}, namespace: "radius-system", secret: "ucp-cert", wantRule: RuleControlPlaneSecret, wantWouldDeny: true},
		{name: "enforce protected secret", opts: Options{Mode: ModeEnforce, ControlPlaneSecrets: secrets}, namespace: "radius-system", secret: "database-secret", wantRule: RuleControlPlaneSecret, wantDenied: true},
		{name: "enforce other secret in control-plane namespace", opts: Options{Mode: ModeEnforce, ControlPlaneSecrets: secrets}, namespace: "radius-system", secret: "app", wantRule: RuleControlPlaneNamespace, wantDenied: true},
		{name: "enforce new secret in control-plane namespace", opts: Options{Mode: ModeEnforce}, namespace: "Radius-System", secret: "app", wantRule: RuleControlPlaneNamespace, wantDenied: true},
		{name: "enforce protected name outside control-plane namespace", opts: Options{Mode: ModeEnforce, ControlPlaneSecrets: secrets}, namespace: "default", secret: "ucp-cert"},
		{name: "enforce distinct cluster", opts: Options{Mode: ModeEnforce, ControlPlaneSecrets: secrets, TargetClusterIsDistinct: true}, namespace: "radius-system", secret: "ucp-cert"},
		{name: "off system namespace", opts: Options{ControlPlaneSecrets: secrets}, namespace: "kube-system", secret: "app"},
		{name: "dryRun system namespace", opts: Options{Mode: ModeDryRun}, namespace: "kube-system", secret: "app", wantRule: RuleSystemNamespace, wantWouldDeny: true},
		{name: "enforce system namespace", opts: Options{Mode: ModeEnforce, ControlPlaneSecrets: secrets}, namespace: "kube-system", secret: "ucp-cert", wantRule: RuleSystemNamespace, wantDenied: true},
		{name: "enforce system namespace on distinct cluster", opts: Options{Mode: ModeEnforce, TargetClusterIsDistinct: true}, namespace: "kube-public", secret: "app", wantRule: RuleSystemNamespace, wantDenied: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			ctx := logr.NewContext(t.Context(), zapr.NewLogger(zap.New(core)))

			err := tt.opts.AdmitSecretReference(ctx, "Applications.Core/secretStores/write", "/secret", tt.namespace, tt.secret)
			if tt.wantDenied {
				denied, ok := errors.AsType[*DeniedError](err)
				require.True(t, ok, "expected a denial, got %v", err)
				require.Equal(t, v1.CodeAdmissionPolicyDenied, denied.Code)
				require.Equal(t, tt.wantRule, denied.Rule)
				require.Equal(t, 1, logs.FilterField(zap.Bool(LogFieldDenied, true)).FilterField(zap.String(LogFieldRule, tt.wantRule)).Len())
				return
			}

			require.NoError(t, err)
			wouldDeny := logs.FilterField(zap.Bool(LogFieldWouldDeny, true)).FilterField(zap.String(LogFieldRule, tt.wantRule))
			require.Equal(t, tt.wantWouldDeny, wouldDeny.Len() == 1)
			if tt.opts.Mode == ModeOff {
				require.Zero(t, logs.Len())
			}
		})
	}
}

func Test_Options_IsControlPlaneSecret(t *testing.T) {
	opts := Options{ControlPlaneSecrets: []string{"ucp-cert", "database-secret"}}
	tests := []struct {
		name   string
		opts   Options
		secret string
		want   bool
	}{
		{name: "listed", opts: opts, secret: "ucp-cert", want: true},
		{name: "not listed", opts: opts, secret: "app-secret"},
		{name: "empty name", opts: opts, secret: ""},
		{name: "no configured secrets", opts: Options{}, secret: "ucp-cert"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.opts.IsControlPlaneSecret(tt.secret))
		})
	}
}

func Test_Options_EffectiveControlPlaneNamespace(t *testing.T) {
	require.Equal(t, "radius-system", Options{}.EffectiveControlPlaneNamespace())
	require.Equal(t, "radius", Options{ControlPlaneNamespace: "radius"}.EffectiveControlPlaneNamespace())
}

func Test_Options_UnmarshalControlPlaneSecrets(t *testing.T) {
	var opts Options
	err := yaml.Unmarshal([]byte("mode: enforce\ncontrolPlaneSecrets: [\"ucp-cert\",\"database-secret\"]\n"), &opts)
	require.NoError(t, err)
	require.Equal(t, []string{"ucp-cert", "database-secret"}, opts.ControlPlaneSecrets)
}

func Test_Options_ClusterScopeCannotBeConfigured(t *testing.T) {
	var opts Options
	require.NoError(t, yaml.Unmarshal([]byte("mode: enforce\ntargetClusterIsDistinct: true\n"), &opts))
	require.False(t, opts.TargetClusterIsDistinct)
	require.True(t, opts.IsControlPlaneNamespace("radius-system"))
}
