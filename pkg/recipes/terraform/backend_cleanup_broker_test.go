// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package terraform

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes/terraform/config/backends"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

type cleanupBroker struct {
	mu     sync.Mutex
	grants []credentialbroker.Grant
}

func (b *cleanupBroker) AWSToken(_ context.Context, grant credentialbroker.Grant) (*credentialbroker.AWSToken, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.grants = append(b.grants, grant)
	return &credentialbroker.AWSToken{
		AccessKeyID: "BROKEREDACCESSKEY", SecretAccessKey: "brokered-secret", SessionToken: "brokered-session",
		Expiration: time.Now().Add(time.Hour), AccountID: "123456789012", Region: "us-west-2",
	}, nil
}

func (b *cleanupBroker) issued() []credentialbroker.Grant {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]credentialbroker.Grant(nil), b.grants...)
}

// recordingS3Executor returns an executor with registered AWS credentials and cloudCredentials whose
// S3 state requests reach a stub store that records the access key signing every request.
func recordingS3Executor(t *testing.T, cloudCredentials CloudCredentials) (*executor, *stateStore, *backendCredentialStub[credentials.AWSCredential], func() []string) {
	t.Helper()
	store := &stateStore{body: emptyStateJSON, etag: cleanupTestETag}
	registered := &backendCredentialStub[credentials.AWSCredential]{value: backendTestAWSCredential(false)}
	var mu sync.Mutex
	var keys []string
	stub := store.s3StubHandler(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := "unsigned"
		if _, rest, ok := strings.Cut(r.Header.Get("Authorization"), "Credential="); ok {
			key, _, _ = strings.Cut(rest, "/")
		}
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		stub.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	e := &executor{awsCredentials: registered, cloudCredentials: cloudCredentials, stateEndpointOverride: server.URL}
	return e, store, registered, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), keys...)
	}
}

func cleanupOperation() dataaccess.Operation {
	return dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: "record", OperationID: "operation"},
		Attempt:  execution.Attempt{ID: "attempt", Generation: 3},
		Work: execution.RoutedWork{
			ResourceID: "/planes/radius/local/resourceGroups/rg/providers/Applications.Datastores/redisCaches/cache",
			Action:     "delete",
		},
	}
}

func s3Settings() *datamodel.TerraformBackend {
	return &datamodel.TerraformBackend{Type: backends.BackendS3, Bucket: cleanupTestBucket, Region: "us-west-2", KeyPrefix: "prefix"}
}

func TestS3StateCleanupUsesBrokeredCredentials(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			broker := &cleanupBroker{}
			e, store, registered, keys := recordingS3Executor(t, CloudCredentials{Mode: mode, Broker: broker})
			op := cleanupOperation()
			ctx := dataaccess.WithOperation(t.Context(), op)

			require.NoError(t, e.deleteCloudStateObject(ctx, s3Settings(), backends.CloudBackendAuth{}, cleanupTestKey))

			require.Equal(t, []string{cleanupTestETag}, store.deletes())
			require.NotEmpty(t, keys())
			for _, key := range keys() {
				require.Equal(t, "BROKEREDACCESSKEY", key)
			}
			require.NotEmpty(t, broker.issued())
			for _, grant := range broker.issued() {
				require.Equal(t, credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work), grant)
			}
			require.Empty(t, registered.planes, "the registered credential must not be read")
		})
	}
}

func TestS3StateCleanupFailsClosedWithoutBrokerBinding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		broker    bool
		operation bool
	}{
		{name: "no held operation", broker: true},
		{name: "no broker", operation: true},
	}
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		for _, tc := range cases {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				broker := &cleanupBroker{}
				cc := CloudCredentials{Mode: mode}
				if tc.broker {
					cc.Broker = broker
				}
				e, _, registered, keys := recordingS3Executor(t, cc)
				ctx := t.Context()
				if tc.operation {
					ctx = dataaccess.WithOperation(ctx, cleanupOperation())
				}

				require.Error(t, e.deleteCloudStateObject(ctx, s3Settings(), backends.CloudBackendAuth{}, cleanupTestKey))

				require.Empty(t, keys(), "no request may reach storage")
				require.Empty(t, broker.issued())
				require.Empty(t, registered.planes, "the registered credential must not be read")
			})
		}
	}
}

func TestAzureStateCleanupFailsClosedInEnforceMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			store := &stateStore{body: emptyStateJSON, etag: cleanupTestETag}
			e, settings := azureCleanupExecutor(t, store)
			registered := &backendCredentialStub[credentials.AzureCredential]{value: backendTestAzureCredential(false)}
			e.azureCredentials = registered
			e.cloudCredentials = CloudCredentials{Mode: mode, Broker: &cleanupBroker{}}
			ctx := dataaccess.WithOperation(t.Context(), cleanupOperation())

			err := e.deleteCloudStateObject(ctx, settings, backends.CloudBackendAuth{}, cleanupTestKey)

			require.ErrorContains(t, err, "Azure Storage")
			require.Empty(t, store.deletes())
			require.Empty(t, registered.planes, "the registered credential must not be read")
		})
	}
}

func TestStateCleanupKeepsRegisteredCredentialsOutsideEnforceMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{"", authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			e, store, registered, keys := recordingS3Executor(t, CloudCredentials{Mode: mode, Broker: &cleanupBroker{}})

			require.NoError(t, e.deleteCloudStateObject(t.Context(), s3Settings(), backends.CloudBackendAuth{}, cleanupTestKey))

			require.Equal(t, []string{cleanupTestETag}, store.deletes())
			for _, key := range keys() {
				require.Equal(t, "registered-access", key)
			}
			require.NotEmpty(t, registered.planes)
		})
	}
}
