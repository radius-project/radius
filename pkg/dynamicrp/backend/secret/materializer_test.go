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

package secret

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/cli/clients_new/generated"
	genfake "github.com/radius-project/radius/pkg/cli/clients_new/generated/fake"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

const testOwnerID = "/planes/radius/local/resourceGroups/test-group/providers/Applications.Test/kafkas/kafka"

func Test_ManagedSecretName(t *testing.T) {
	ownerID, err := resources.ParseResource(testOwnerID)
	require.NoError(t, err)

	name := ManagedSecretName(ownerID)

	// The name is <ownerName>-<shortHash>-secrets: readable prefix, disambiguating hash, reserved suffix.
	require.True(t, strings.HasPrefix(name, "kafka-"), "name should start with the owner name: %q", name)
	require.True(t, strings.HasSuffix(name, managedSecretNameSuffix), "name should end with the reserved suffix: %q", name)

	// Deterministic: the same owner ID always yields the same managed secret name (Materialize/Delete rely
	// on this).
	require.Equal(t, name, ManagedSecretName(ownerID))

	// Uniqueness: a different resource type with the SAME name in the SAME resource group must not collide.
	other, err := resources.ParseResource("/planes/radius/local/resourceGroups/test-group/providers/Applications.Test/queues/kafka")
	require.NoError(t, err)
	require.NotEqual(t, name, ManagedSecretName(other), "same name but different type must not collide")
}

// rfc1123Label matches a valid Kubernetes object name (lowercase alphanumeric and '-', start/end
// alphanumeric, 1-63 chars).
var rfc1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func Test_ManagedSecretName_ValidKubernetesName(t *testing.T) {
	cases := map[string]string{
		"simple lowercase":      "/planes/radius/local/resourceGroups/rg/providers/Applications.Test/kafkas/kafka",
		"uppercase in name":     "/planes/radius/local/resourceGroups/rg/providers/Applications.Test/kafkas/MyKafka",
		"underscores/dots":      "/planes/radius/local/resourceGroups/rg/providers/Applications.Test/kafkas/my_kafka.instance",
		"very long owner name":  "/planes/radius/local/resourceGroups/rg/providers/Applications.Test/kafkas/" + strings.Repeat("a", 120),
		"long name upper mixed": "/planes/radius/local/resourceGroups/rg/providers/Applications.Test/kafkas/" + strings.Repeat("AbC-", 30),
	}
	for label, id := range cases {
		t.Run(label, func(t *testing.T) {
			ownerID, err := resources.ParseResource(id)
			require.NoError(t, err)

			name := ManagedSecretName(ownerID)

			require.LessOrEqual(t, len(name), managedSecretNameMaxLength, "name exceeds the 63-char limit: %q", name)
			require.Regexp(t, rfc1123Label, name, "name is not a valid RFC 1123 label: %q", name)
			require.Equal(t, name, ManagedSecretName(ownerID), "name must be deterministic")
		})
	}
}

func Test_Materialize(t *testing.T) {
	var capturedName string
	var captured generated.GenericResource

	transport := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
		GenericResourcesServer: genfake.GenericResourcesServer{
			BeginCreateOrUpdate: func(ctx context.Context, resourceName string, params generated.GenericResource, options *generated.GenericResourcesClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
				capturedName = resourceName
				captured = params
				resp.SetTerminalResponse(http.StatusOK, generated.GenericResourcesClientCreateOrUpdateResponse{}, nil)
				return
			},
		},
	})

	m := NewMaterializer(&arm.ClientOptions{Transport: transport})

	result, err := m.Materialize(t.Context(), Request{
		OwnerResourceID: testOwnerID,
		EnvironmentID:   "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/environments/env",
		ApplicationID:   "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/applications/app",
		Data:            map[string]string{"connectionString": "abc"},
	})
	require.NoError(t, err)

	ownerID, err := resources.ParseResource(testOwnerID)
	require.NoError(t, err)
	expectedName := ManagedSecretName(ownerID)

	require.Equal(t, expectedName, capturedName)
	require.Equal(t, expectedName, result.Name)
	require.Equal(t, "/planes/radius/local/resourceGroups/test-group/providers/Radius.Security/secrets/"+expectedName, result.ID)

	require.Equal(t, "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/environments/env", captured.Properties["environment"])
	require.Equal(t, "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/applications/app", captured.Properties["application"])

	data, ok := captured.Properties["data"].(map[string]any)
	require.True(t, ok)
	connectionString, ok := data["connectionString"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "abc", connectionString["value"])
}

func Test_Materialize_OmitsEmptyApplication(t *testing.T) {
	var captured generated.GenericResource

	transport := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
		GenericResourcesServer: genfake.GenericResourcesServer{
			BeginCreateOrUpdate: func(ctx context.Context, resourceName string, params generated.GenericResource, options *generated.GenericResourcesClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
				captured = params
				resp.SetTerminalResponse(http.StatusOK, generated.GenericResourcesClientCreateOrUpdateResponse{}, nil)
				return
			},
		},
	})

	m := NewMaterializer(&arm.ClientOptions{Transport: transport})

	_, err := m.Materialize(t.Context(), Request{
		OwnerResourceID: testOwnerID,
		EnvironmentID:   "env",
		Data:            map[string]string{"connectionString": "abc"},
	})
	require.NoError(t, err)

	_, hasApp := captured.Properties["application"]
	require.False(t, hasApp)
}

func Test_Materialize_InvalidOwnerID(t *testing.T) {
	m := NewMaterializer(&arm.ClientOptions{})
	_, err := m.Materialize(t.Context(), Request{OwnerResourceID: "not-an-id", Data: map[string]string{"k": "v"}})
	require.Error(t, err)
}

func Test_clientOptions_PreservesArmFields(t *testing.T) {
	// Sibling arm.ClientOptions fields (e.g. DisableRPRegistration, which sdk.NewClientOptions sets to
	// true) must survive the per-request copy; only APIVersion is overridden.
	m := &clientMaterializer{armClientOptions: &arm.ClientOptions{
		DisableRPRegistration: true,
		AuxiliaryTenants:      []string{"tenant-a"},
	}}

	opts := m.clientOptions()

	require.True(t, opts.DisableRPRegistration, "DisableRPRegistration must be preserved")
	require.Equal(t, []string{"tenant-a"}, opts.AuxiliaryTenants, "AuxiliaryTenants must be preserved")
	require.Equal(t, securitySecretsAPIVersion, opts.APIVersion, "APIVersion must be overridden")

	// The shared options must not be mutated by the copy.
	require.Empty(t, m.armClientOptions.APIVersion, "source options must not be mutated")
}

func Test_clientOptions_NilSource(t *testing.T) {
	m := &clientMaterializer{}
	opts := m.clientOptions()
	require.Equal(t, securitySecretsAPIVersion, opts.APIVersion)
}

func Test_Delete(t *testing.T) {
	var capturedName string

	transport := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
		GenericResourcesServer: genfake.GenericResourcesServer{
			BeginDelete: func(ctx context.Context, resourceName string, options *generated.GenericResourcesClientBeginDeleteOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientDeleteResponse], errResp azfake.ErrorResponder) {
				capturedName = resourceName
				resp.SetTerminalResponse(http.StatusOK, generated.GenericResourcesClientDeleteResponse{}, nil)
				return
			},
		},
	})

	m := NewMaterializer(&arm.ClientOptions{Transport: transport})

	require.NoError(t, m.Delete(t.Context(), testOwnerID, false))
	ownerID, err := resources.ParseResource(testOwnerID)
	require.NoError(t, err)
	require.Equal(t, ManagedSecretName(ownerID), capturedName)
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func Test_Delete_PassesForce(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			fake := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
				GenericResourcesServer: genfake.GenericResourcesServer{
					BeginDelete: func(ctx context.Context, resourceName string, options *generated.GenericResourcesClientBeginDeleteOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientDeleteResponse], errResp azfake.ErrorResponder) {
						resp.SetTerminalResponse(http.StatusOK, generated.GenericResourcesClientDeleteResponse{}, nil)
						return
					},
				},
			})
			var deleteQuery string
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodDelete {
					deleteQuery = req.URL.RawQuery
				}
				return fake.Do(req)
			})

			m := NewMaterializer(&arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}})
			require.NoError(t, m.Delete(t.Context(), testOwnerID, force))
			require.Equal(t, force, strings.Contains(deleteQuery, "force=true"), deleteQuery)
		})
	}
}

func Test_Delete_NotFoundIsIgnored(t *testing.T) {
	transport := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
		GenericResourcesServer: genfake.GenericResourcesServer{
			BeginDelete: func(ctx context.Context, resourceName string, options *generated.GenericResourcesClientBeginDeleteOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientDeleteResponse], errResp azfake.ErrorResponder) {
				errResp.SetResponseError(http.StatusNotFound, "NotFound")
				return
			},
		},
	})

	m := NewMaterializer(&arm.ClientOptions{Transport: transport})

	require.NoError(t, m.Delete(t.Context(), testOwnerID, false))
}

func Test_Delete_RetriesOnConflict(t *testing.T) {
	deleteConflictInterval = time.Millisecond
	t.Cleanup(func() { deleteConflictInterval = 2 * time.Second })

	calls := 0
	transport := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
		GenericResourcesServer: genfake.GenericResourcesServer{
			BeginDelete: func(ctx context.Context, resourceName string, options *generated.GenericResourcesClientBeginDeleteOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientDeleteResponse], errResp azfake.ErrorResponder) {
				calls++
				if calls < 3 {
					errResp.SetResponseError(http.StatusConflict, "Conflict")
					return
				}
				resp.SetTerminalResponse(http.StatusOK, generated.GenericResourcesClientDeleteResponse{}, nil)
				return
			},
		},
	})

	m := NewMaterializer(&arm.ClientOptions{Transport: transport})

	require.NoError(t, m.Delete(t.Context(), testOwnerID, false))
	require.Equal(t, 3, calls)
}

func Test_Delete_ConflictTimesOut(t *testing.T) {
	deleteConflictInterval = time.Millisecond
	deleteConflictTimeout = 20 * time.Millisecond
	t.Cleanup(func() {
		deleteConflictInterval = 2 * time.Second
		deleteConflictTimeout = 2 * time.Minute
	})

	transport := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
		GenericResourcesServer: genfake.GenericResourcesServer{
			BeginDelete: func(ctx context.Context, resourceName string, options *generated.GenericResourcesClientBeginDeleteOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientDeleteResponse], errResp azfake.ErrorResponder) {
				errResp.SetResponseError(http.StatusConflict, "Conflict")
				return
			},
		},
	})

	m := NewMaterializer(&arm.ClientOptions{Transport: transport})

	require.ErrorContains(t, m.Delete(t.Context(), testOwnerID, false), "failed to delete managed secret")
}

func Test_ProviderRequestHeaders(t *testing.T) {
	op := dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()},
		Attempt:  execution.Attempt{ID: uuid.NewString(), Generation: 3, Proof: strings.Repeat("A", 43)},
	}
	wantEnvelope, err := op.Envelope.MarshalHeader()
	require.NoError(t, err)
	wantAttempt, err := execution.FormatAttemptHeader(op.Attempt)
	require.NoError(t, err)

	tests := []struct {
		name string
		ctx  func(*testing.T) context.Context
		want bool
	}{
		{name: "held operation", ctx: func(t *testing.T) context.Context { return dataaccess.WithOperation(t.Context(), op) }, want: true},
		{name: "no operation", ctx: func(t *testing.T) context.Context { return t.Context() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := genfake.NewServerFactoryTransport(&genfake.ServerFactory{
				GenericResourcesServer: genfake.GenericResourcesServer{
					BeginCreateOrUpdate: func(ctx context.Context, resourceName string, params generated.GenericResource, options *generated.GenericResourcesClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
						resp.SetTerminalResponse(http.StatusOK, generated.GenericResourcesClientCreateOrUpdateResponse{}, nil)
						return
					},
					BeginDelete: func(ctx context.Context, resourceName string, options *generated.GenericResourcesClientBeginDeleteOptions) (resp azfake.PollerResponder[generated.GenericResourcesClientDeleteResponse], errResp azfake.ErrorResponder) {
						resp.SetTerminalResponse(http.StatusOK, generated.GenericResourcesClientDeleteResponse{}, nil)
						return
					},
				},
			})
			seen := map[string]http.Header{}
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPut || req.Method == http.MethodDelete {
					seen[req.Method] = req.Header.Clone()
				}
				return fake.Do(req)
			})

			m := NewMaterializer(&arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}})
			ctx := tc.ctx(t)
			_, err := m.Materialize(ctx, Request{
				OwnerResourceID: testOwnerID,
				EnvironmentID:   "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/environments/env",
				Data:            map[string]string{"k": "v"},
			})
			require.NoError(t, err)
			require.NoError(t, m.Delete(ctx, testOwnerID, false))

			for _, method := range []string{http.MethodPut, http.MethodDelete} {
				header, ok := seen[method]
				require.True(t, ok, method)
				if !tc.want {
					require.Empty(t, header.Get(execution.EnvelopeHeader), method)
					require.Empty(t, header.Get(execution.AttemptHeader), method)
					continue
				}
				require.Equal(t, wantEnvelope, header.Get(execution.EnvelopeHeader), method)
				require.Equal(t, wantAttempt, header.Get(execution.AttemptHeader), method)
			}
		})
	}
}
