// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package terraform

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes/terraform/config/backends"
	"github.com/radius-project/radius/pkg/recipes/terraform/config/providers"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

func azureBackendSettings() *datamodel.TerraformBackend {
	return &datamodel.TerraformBackend{Type: backends.BackendAzureRM, StorageAccountName: "account", ContainerName: "state", KeyPrefix: "prefix"}
}

func TestS3BackendUsesBrokeredCredentials(t *testing.T) {
	broker := &cleanupBroker{}
	registered := &backendCredentialStub[credentials.AWSCredential]{value: backendTestAWSCredential(false)}
	e := executor{awsCredentials: registered, cloudCredentials: CloudCredentials{Mode: authz.ModeEnforce, Broker: broker}}
	op := cleanupOperation()
	env := map[string]string{
		"AWS_PROFILE": "host", "AWS_ACCESS_KEY_ID": "host-access", "AWS_SECRET_ACCESS_KEY": "host-secret",
		"AWS_WEB_IDENTITY_TOKEN_FILE": "/host/token", "AWS_ROLE_ARN": "arn:aws:iam::1:role/host", "KEEP": "me",
	}

	auth, err := e.resolveBackendAuth(dataaccess.WithOperation(t.Context(), op), s3Settings(), t.TempDir(), env)
	require.NoError(t, err)
	require.Equal(t, backends.CloudBackendAuth{}, auth)
	require.Equal(t, map[string]string{
		"AWS_ACCESS_KEY_ID":           "BROKEREDACCESSKEY",
		"AWS_SECRET_ACCESS_KEY":       "brokered-secret",
		"AWS_SESSION_TOKEN":           "brokered-session",
		"AWS_SHARED_CREDENTIALS_FILE": os.DevNull,
		"AWS_CONFIG_FILE":             os.DevNull,
		"AWS_SHARED_CONFIG_FILE":      os.DevNull,
		"AWS_EC2_METADATA_DISABLED":   "true",
		"KEEP":                        "me",
	}, env)
	require.Equal(t, []credentialbroker.Grant{credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work)}, broker.issued())
	require.Empty(t, registered.names, "brokered modes must not read the registered credential")
}

func TestBrokeredBackendFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		backend     *datamodel.TerraformBackend
		noOperation bool
		noBroker    bool
		env         map[string]string
	}{
		"s3 without operation":   {backend: s3Settings(), noOperation: true},
		"s3 without broker":      {backend: s3Settings(), noBroker: true},
		"s3 endpoint override":   {backend: s3Settings(), env: map[string]string{"AWS_ENDPOINT_URL_S3": "http://emulator"}},
		"azurerm with operation": {backend: azureBackendSettings()},
	} {
		t.Run(name, func(t *testing.T) {
			broker := &cleanupBroker{}
			awsRegistered := &backendCredentialStub[credentials.AWSCredential]{value: backendTestAWSCredential(false)}
			azureRegistered := &backendCredentialStub[credentials.AzureCredential]{value: backendTestAzureCredential(false)}
			cc := CloudCredentials{Mode: authz.ModeEnforce}
			if !tc.noBroker {
				cc.Broker = broker
			}
			e := executor{awsCredentials: awsRegistered, azureCredentials: azureRegistered, cloudCredentials: cc}
			ctx := t.Context()
			if !tc.noOperation {
				ctx = dataaccess.WithOperation(ctx, cleanupOperation())
			}
			env := tc.env
			if env == nil {
				env = map[string]string{}
			}
			_, err := e.resolveBackendAuth(ctx, tc.backend, t.TempDir(), env)
			require.Error(t, err)
			require.Empty(t, awsRegistered.names)
			require.Empty(t, azureRegistered.names)
			require.NotContains(t, env, "AWS_SESSION_TOKEN")
			require.Empty(t, broker.issued())
		})
	}
}

func TestExecutorSelectsBrokeredTerraformProviders(t *testing.T) {
	e := executor{cloudCredentials: CloudCredentials{Mode: authz.ModeEnforce, Broker: &cleanupBroker{}}}
	configured := e.terraformProviders()
	ctx := dataaccess.WithOperation(t.Context(), cleanupOperation())
	config, err := configured[providers.AWSProviderName].BuildConfig(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "BROKEREDACCESSKEY", config["access_key"])
	require.Equal(t, "brokered-session", config["token"])

	_, err = configured[providers.AWSProviderName].BuildConfig(t.Context(), nil)
	require.Error(t, err, "brokered provider configuration requires a held operation")

	for _, mode := range []authz.Mode{"", authz.ModeOff, authz.ModeDryRun} {
		e := executor{cloudCredentials: CloudCredentials{Mode: mode, Broker: &cleanupBroker{}}}
		registered := providers.GetUCPConfiguredTerraformProviders(nil, nil)[providers.AWSProviderName]
		require.IsType(t, registered, e.terraformProviders()[providers.AWSProviderName],
			"%q must build providers from the registered credential", mode)
	}
}
