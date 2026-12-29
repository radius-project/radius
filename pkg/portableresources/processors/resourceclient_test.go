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

package processors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/azure/armauth"
	"github.com/radius-project/radius/pkg/azure/clientv2"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/components/kubernetesclient/kubernetesclientprovider"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/test/k8sutil"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	ARMResourceID                    = "/subscriptions/0000/resourceGroups/test-rg/providers/Microsoft.Compute/virtualMachines/test-vm"
	ARMProviderPath                  = "/subscriptions/0000/providers/Microsoft.Compute"
	AzureUCPResourceID               = "/planes/azure/azurecloud/subscriptions/0000/resourceGroups/test-rg/providers/Microsoft.Compute/virtualMachines/test-vm"
	ARMAPIVersion                    = "2020-01-01"
	AWSResourceID                    = "/planes/aws/aws/accounts/0000/regions/us-east-1/providers/AWS.Kinesis/Streams/test-stream"
	KubernetesCoreGroupResourceID    = "/planes/kubernetes/local/namespaces/test-namespace/providers/core/Secret/test-name"
	KubernetesNonCoreGroupResourceID = "/planes/kubernetes/local/namespaces/test-namespace/providers/apps/Deployment/test-name"

	// ARMExtensionResourceID is an Azure extension resource (a Microsoft.Authorization/locks resource
	// attached to a Microsoft.DocumentDB/databaseAccounts resource), as described in
	// https://github.com/radius-project/radius/issues/12694.
	ARMExtensionResourceID   = "/subscriptions/0000/resourceGroups/test-rg/providers/Microsoft.DocumentDB/databaseAccounts/test-account/providers/Microsoft.Authorization/locks/test-lock"
	ARMExtensionProviderPath = "/subscriptions/0000/providers/Microsoft.Authorization"
)

func Test_Delete_InvalidResourceID(t *testing.T) {
	c := NewResourceClient(nil, nil, nil)
	err := c.Delete(t.Context(), "invalid")
	require.Error(t, err)
}

func Test_NewResourceClientFactory(t *testing.T) {
	controlPlaneProvider := kubernetesclientprovider.FromConfig(&rest.Config{Host: "https://control-plane.example.com"})
	factory := NewResourceClientFactory(nil, nil, controlPlaneProvider)

	t.Run("uses control-plane provider when target config is nil", func(t *testing.T) {
		client, ok := factory(nil).(*resourceClient)
		require.True(t, ok)
		require.Same(t, controlPlaneProvider, client.kubernetesClient)
	})

	t.Run("uses tuned copy of target config", func(t *testing.T) {
		targetConfig := &rest.Config{
			Host:  "https://target.example.com",
			QPS:   1,
			Burst: 2,
		}

		client, ok := factory(targetConfig).(*resourceClient)
		require.True(t, ok)
		require.NotSame(t, controlPlaneProvider, client.kubernetesClient)
		require.NotSame(t, targetConfig, client.kubernetesClient.Config())
		require.Equal(t, targetConfig.Host, client.kubernetesClient.Config().Host)
		require.Equal(t, kubeutil.DefaultServerQPS, client.kubernetesClient.Config().QPS)
		require.Equal(t, kubeutil.DefaultServerBurst, client.kubernetesClient.Config().Burst)
		require.Equal(t, float32(1), targetConfig.QPS)
		require.Equal(t, 2, targetConfig.Burst)
	})
}

func Test_Delete_ARM(t *testing.T) {
	t.Run("failure - delete fails", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMResourceID, handleJSONResponse(t, v1.ErrorResponse{
			Error: &v1.ErrorDetails{
				Code: v1.CodeConflict,
			},
		}, 409))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMResourceID)
		require.Error(t, err)
		require.IsType(t, &ResourceError{}, err)
	})

	t.Run("success - lookup API Version (default)", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMResourceID, handleDeleteSuccess())
		mux.HandleFunc(ARMProviderPath, handleJSONResponse(t, armresources.Provider{
			Namespace: new("Microsoft.Compute"),
			ResourceTypes: []*armresources.ProviderResourceType{
				{
					ResourceType: new("anotherType"),
					APIVersions:  []*string{},
				},
				{
					ResourceType:      new("virtualMachines"),
					DefaultAPIVersion: new(ARMAPIVersion),
					APIVersions:       []*string{new(ARMAPIVersion)},
				},
			},
		}, 200))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMResourceID)
		require.NoError(t, err)
	})

	t.Run("success - lookup API Version (first available)", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMResourceID, handleDeleteSuccess())
		mux.HandleFunc(ARMProviderPath, handleJSONResponse(t, armresources.Provider{
			Namespace: new("Microsoft.Compute"),
			ResourceTypes: []*armresources.ProviderResourceType{
				{
					ResourceType: new("virtualMachines"),
					APIVersions:  []*string{new("2020-01-01"), new("2020-01-02")},
				},
			},
		}, 200))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMResourceID)
		require.NoError(t, err)
	})

	t.Run("success - deletion returns 404", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMResourceID, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				handleDeleteSuccess()(w, r)
				return
			}
			handleJSONResponse(t, map[string]any{
				"error": map[string]string{"code": "ResourceNotFound", "message": "resource is absent"},
			}, http.StatusNotFound)(w, r)
		})
		mux.HandleFunc(ARMProviderPath, handleJSONResponse(t, armresources.Provider{
			Namespace: new("Microsoft.Compute"),
			ResourceTypes: []*armresources.ProviderResourceType{
				{
					ResourceType: new("anotherType"),
					APIVersions:  []*string{},
				},
				{
					ResourceType:      new("virtualMachines"),
					DefaultAPIVersion: new(ARMAPIVersion),
					APIVersions:       []*string{new(ARMAPIVersion)},
				},
			},
		}, 200))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMResourceID)
		require.NoError(t, err)
	})

	t.Run("failure - lookup API Version - provider not found", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMProviderPath, handleNotFound(t))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMResourceID)
		require.Error(t, err)
		require.IsType(t, &ResourceError{}, err)
	})

	t.Run("failure - lookup API Version - resource type not found", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMProviderPath, handleJSONResponse(t, armresources.Provider{
			Namespace:     new("Microsoft.Compute"),
			ResourceTypes: []*armresources.ProviderResourceType{},
		}, 200))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMResourceID)
		require.Error(t, err)
		require.IsType(t, &ResourceError{}, err)
		require.Contains(t, err.Error(), "could not find API version for type \"Microsoft.Compute/virtualMachines\", type was not found")
	})

	t.Run("failure - lookup API Version - no api versions", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMProviderPath, handleJSONResponse(t, armresources.Provider{
			Namespace: new("Microsoft.Compute"),
			ResourceTypes: []*armresources.ProviderResourceType{
				{
					ResourceType: new("virtualMachines"),
					APIVersions:  []*string{},
				},
			},
		}, 200))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMResourceID)
		require.Error(t, err)
		require.IsType(t, &ResourceError{}, err)
		require.Contains(t, err.Error(), "could not find API version for type \"Microsoft.Compute/virtualMachines\", no supported API versions")
	})

	t.Run("success - lookup API Version - extension resource", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(ARMExtensionResourceID, handleDeleteSuccess())
		mux.HandleFunc(ARMExtensionProviderPath, handleJSONResponse(t, armresources.Provider{
			Namespace: new("Microsoft.Authorization"),
			ResourceTypes: []*armresources.ProviderResourceType{
				{
					ResourceType:      new("locks"),
					DefaultAPIVersion: new(ARMAPIVersion),
					APIVersions:       []*string{new(ARMAPIVersion)},
				},
			},
		}, 200))

		server := httptest.NewServer(mux)
		defer server.Close()

		c := NewResourceClient(newArmOptions(server.URL), nil, nil)
		c.armClientOptions = newClientOptions(server.Client(), server.URL)

		err := c.Delete(t.Context(), ARMExtensionResourceID)
		require.NoError(t, err)
	})
}

func Test_Delete_ARM_NestedChildTypeFallback(t *testing.T) {
	const (
		shareID          = "/subscriptions/0000/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/account/fileServices/default/shares/share"
		storagePath      = "/subscriptions/0000/providers/Microsoft.Storage"
		mongoID          = "/subscriptions/0000/resourceGroups/test-rg/providers/Microsoft.DocumentDB/databaseAccounts/account/mongodbDatabases/db"
		documentDBPath   = "/subscriptions/0000/providers/Microsoft.DocumentDB"
		extensionChildID = "/subscriptions/0000/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/account/providers/Microsoft.Test/parents/parent/children/child"
		testProviderPath = "/subscriptions/0000/providers/Microsoft.Test"
	)

	resourceType := func(name string, versions ...string) *armresources.ProviderResourceType {
		rt := &armresources.ProviderResourceType{ResourceType: new(name)}
		for _, version := range versions {
			rt.APIVersions = append(rt.APIVersions, new(version))
		}
		return rt
	}

	tests := []struct {
		name            string
		id              string
		providerPath    string
		types           []*armresources.ProviderResourceType
		rejectedVersion string
		wantVersion     string
		wantErr         string
	}{
		{
			name:         "nested child absent from metadata uses top-level type",
			id:           shareID,
			providerPath: storagePath,
			types:        []*armresources.ProviderResourceType{resourceType("storageAccounts", "top-level")},
			wantVersion:  "top-level",
		},
		{
			name:            "missing child type retries next parent version after read rejection",
			id:              shareID,
			providerPath:    storagePath,
			types:           []*armresources.ProviderResourceType{resourceType("storageAccounts", "2026-10-01", "2025-08-01")},
			rejectedVersion: "2026-10-01",
			wantVersion:     "2025-08-01",
		},
		{
			name:         "nearest listed parent is preferred",
			id:           shareID,
			providerPath: storagePath,
			types: []*armresources.ProviderResourceType{
				resourceType("storageAccounts", "top-level"),
				resourceType("storageAccounts/fileServices", "parent"),
			},
			wantVersion: "parent",
		},
		{
			name:         "exact child type is preferred",
			id:           shareID,
			providerPath: storagePath,
			types: []*armresources.ProviderResourceType{
				resourceType("storageAccounts", "top-level"),
				resourceType("storageAccounts/fileServices/shares", "exact"),
			},
			wantVersion: "exact",
		},
		{
			name:         "single-level child absent from metadata uses parent type",
			id:           mongoID,
			providerPath: documentDBPath,
			types:        []*armresources.ProviderResourceType{resourceType("databaseAccounts", "top-level")},
			wantVersion:  "top-level",
		},
		{
			name:         "extension child absent from metadata uses extension parent type",
			id:           extensionChildID,
			providerPath: testProviderPath,
			types:        []*armresources.ProviderResourceType{resourceType("parents", "extension-parent")},
			wantVersion:  "extension-parent",
		},
		{
			name:         "no listed type or parent",
			id:           shareID,
			providerPath: storagePath,
			types:        []*armresources.ProviderResourceType{resourceType("blobServices", "unrelated")},
			wantErr:      `could not find API version for type "Microsoft.Storage/storageAccounts/fileServices/shares", type was not found`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var calls []string
			var mu sync.Mutex
			mux := http.NewServeMux()
			mux.HandleFunc(tt.providerPath, handleJSONResponse(t, armresources.Provider{ResourceTypes: tt.types}, http.StatusOK))
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				version := r.URL.Query().Get("api-version")
				calls = append(calls, r.Method+" "+r.URL.Path+" "+version)
				if r.URL.Path != tt.id {
					http.NotFound(w, r)
					return
				}
				if r.Method == http.MethodGet && version == tt.rejectedVersion {
					handleJSONResponse(t, v1.ErrorResponse{
						Error: &v1.ErrorDetails{Code: "InvalidApiVersionParameter"},
					}, http.StatusBadRequest)(w, r)
					return
				}
				handleDeleteSuccess()(w, r)
			})

			server := httptest.NewServer(mux)
			defer server.Close()

			c := NewResourceClient(newArmOptions(server.URL), nil, nil)
			c.armClientOptions = newClientOptions(server.Client(), server.URL)

			err := c.Delete(t.Context(), tt.id)
			mu.Lock()
			defer mu.Unlock()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Empty(t, calls)
				return
			}

			require.NoError(t, err)
			var want []string
			if tt.rejectedVersion != "" {
				want = append(want, "GET "+tt.id+" "+tt.rejectedVersion)
			}
			want = append(want, "GET "+tt.id+" "+tt.wantVersion, "DELETE "+tt.id+" "+tt.wantVersion)
			require.Equal(t, want, calls)
		})
	}
}

func Test_Delete_Kubernetes(t *testing.T) {
	// Note: unfortunately there isn't a great way to test a deletion failure with the runtime client.

	t.Run("success - lookup API Version (preferred namespaced resources)", func(t *testing.T) {
		client := fake.NewClientBuilder().WithObjects(&corev1.Secret{
			Name:      "test-name",
			Namespace: "test-namespace",
		}).Build()

		dc := &k8sutil.DiscoveryClient{
			Resources: []*metav1.APIResourceList{
				{
					GroupVersion: "v1",
					APIResources: []metav1.APIResource{
						{
							Name:    "api1",
							Version: "v1",
							Kind:    "Secret",
						},
					},
				},
			},
		}

		kcp := kubernetesclientprovider.FromConfig(nil)
		kcp.SetRuntimeClient(client)
		kcp.SetDiscoveryClient(dc)

		c := NewResourceClient(nil, nil, kcp)

		err := c.Delete(t.Context(), KubernetesCoreGroupResourceID)
		require.NoError(t, err)
	})

	t.Run("success - lookup API Version (preferred empty namespace)", func(t *testing.T) {
		client := fake.NewClientBuilder().WithObjects(&corev1.Secret{
			Name: "test-name",
		}).Build()

		dc := &k8sutil.DiscoveryClient{
			Resources: []*metav1.APIResourceList{
				{
					GroupVersion: "v1",
					APIResources: []metav1.APIResource{
						{
							Name:    "api1",
							Version: "v1",
							Kind:    "Secret",
						},
					},
				},
			},
		}

		kcp := kubernetesclientprovider.FromConfig(nil)
		kcp.SetRuntimeClient(client)
		kcp.SetDiscoveryClient(dc)

		c := NewResourceClient(nil, nil, kcp)

		err := c.Delete(t.Context(), KubernetesCoreGroupResourceID)
		require.NoError(t, err)
	})

	t.Run("failure - lookup API Version - resource list not found", func(t *testing.T) {
		client := fake.NewClientBuilder().WithObjects(&corev1.Secret{
			Name:      "test-name",
			Namespace: "test-namespace",
		}).Build()

		dc := &k8sutil.DiscoveryClient{
			Resources: []*metav1.APIResourceList{},
		}

		kcp := kubernetesclientprovider.FromConfig(nil)
		kcp.SetRuntimeClient(client)
		kcp.SetDiscoveryClient(dc)

		c := NewResourceClient(nil, nil, kcp)

		err := c.Delete(t.Context(), KubernetesCoreGroupResourceID)
		require.Error(t, err)
		require.Contains(t, err.Error(), "could not find API version for type \"core/Secret\", type was not found")
	})
}

func Test_Delete_UCP(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(AWSResourceID, handleDeleteSuccess())

		server := httptest.NewServer(mux)
		defer server.Close()

		connection, err := sdk.NewDirectConnection(server.URL)
		require.NoError(t, err)

		c := NewResourceClient(nil, connection, nil)

		err = c.Delete(t.Context(), AWSResourceID)
		require.NoError(t, err)
	})

	t.Run("success - delete returns 404", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(AWSResourceID, handleNotFound(t))

		server := httptest.NewServer(mux)
		defer server.Close()

		connection, err := sdk.NewDirectConnection(server.URL)
		require.NoError(t, err)

		c := NewResourceClient(nil, connection, nil)

		err = c.Delete(t.Context(), AWSResourceID)
		require.NoError(t, err)
	})

	t.Run("failure - delete fails", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(AWSResourceID, handleJSONResponse(t, v1.ErrorResponse{
			Error: &v1.ErrorDetails{
				Code: v1.CodeConflict,
			},
		}, 409))

		server := httptest.NewServer(mux)
		defer server.Close()

		connection, err := sdk.NewDirectConnection(server.URL)
		require.NoError(t, err)

		c := NewResourceClient(nil, connection, nil)

		err = c.Delete(t.Context(), AWSResourceID)
		require.Error(t, err)
		require.IsType(t, &ResourceError{}, err)
	})
}

func Test_Delete_RadiusAPIVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		resourceID   string
		providerPath string
		typeName     string
		versions     map[string]any
		defaultVer   string
		summaryCode  int
		deleteCode   int
		asyncDelete  bool
		wantVersion  string
		wantErr      string
	}{
		{
			name:         "Radius.Core modern API version",
			resourceID:   "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/dev",
			providerPath: "/planes/radius/local/providers/Radius.Core",
			typeName:     "environments",
			versions:     map[string]any{"2025-08-01-preview": map[string]any{}},
			summaryCode:  http.StatusOK,
			deleteCode:   http.StatusOK,
			wantVersion:  "2025-08-01-preview",
		},
		{
			name:         "Applications.Core legacy API version",
			resourceID:   "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/containers/app",
			providerPath: "/planes/radius/local/providers/Applications.Core",
			typeName:     "containers",
			versions:     map[string]any{"2023-10-01-preview": map[string]any{}},
			summaryCode:  http.StatusOK,
			deleteCode:   http.StatusOK,
			wantVersion:  "2023-10-01-preview",
		},
		{
			name:         "UDT non-date version",
			resourceID:   "/planes/radius/local/resourceGroups/test-rg/providers/MyCompany.Custom/widgets/w1",
			providerPath: "/planes/radius/local/providers/MyCompany.Custom",
			typeName:     "widgets",
			versions:     map[string]any{"v1alpha1": map[string]any{}},
			summaryCode:  http.StatusOK,
			deleteCode:   http.StatusOK,
			wantVersion:  "v1alpha1",
		},
		{
			name:         "Radius delete returns 404 after version lookup",
			resourceID:   "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/dev",
			providerPath: "/planes/radius/local/providers/Radius.Core",
			typeName:     "environments",
			versions:     map[string]any{"2025-08-01-preview": map[string]any{}},
			summaryCode:  http.StatusOK,
			deleteCode:   http.StatusNotFound,
			wantVersion:  "2025-08-01-preview",
		},
		{
			name:         "Radius async delete polls to completion",
			resourceID:   "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/dev",
			providerPath: "/planes/radius/local/providers/Radius.Core",
			typeName:     "environments",
			versions:     map[string]any{"2025-08-01-preview": map[string]any{}},
			summaryCode:  http.StatusOK,
			deleteCode:   http.StatusAccepted,
			asyncDelete:  true,
			wantVersion:  "2025-08-01-preview",
		},
		{
			name:         "missing provider summary returns error without deleting",
			resourceID:   "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/dev",
			providerPath: "/planes/radius/local/providers/Radius.Core",
			summaryCode:  http.StatusNotFound,
			wantErr:      "404",
		},
		{
			name:         "empty API versions returns error without deleting",
			resourceID:   "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/dev",
			providerPath: "/planes/radius/local/providers/Radius.Core",
			typeName:     "environments",
			versions:     map[string]any{},
			summaryCode:  http.StatusOK,
			wantErr:      `resource type "Radius.Core/environments" has no supported API versions`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gotDeleteVersion string
			deleteCalled := false
			mux := http.NewServeMux()
			var serverURL string
			operationPath := "/planes/radius/local/providers/Radius.Core/locations/global/operationStatuses/op-1"
			mux.HandleFunc(tt.providerPath, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.summaryCode)
				if tt.summaryCode != http.StatusOK {
					_ = json.NewEncoder(w).Encode(v1.ErrorResponse{
						Error: &v1.ErrorDetails{Code: v1.CodeNotFound, Message: "provider not found"},
					})
					return
				}

				rt := map[string]any{"apiVersions": tt.versions}
				if tt.defaultVer != "" {
					rt["defaultApiVersion"] = tt.defaultVer
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": "test",
					"resourceTypes": map[string]any{
						tt.typeName: rt,
					},
				})
			})
			mux.HandleFunc(operationPath, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "Succeeded"})
			})
			mux.HandleFunc(tt.resourceID, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodDelete, r.Method)
				deleteCalled = true
				gotDeleteVersion = r.URL.Query().Get("api-version")
				if tt.deleteCode == http.StatusNotFound {
					handleNotFound(t)(w, r)
					return
				}
				if tt.asyncDelete {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Azure-AsyncOperation", serverURL+operationPath+"?api-version="+gotDeleteVersion)
					w.WriteHeader(http.StatusAccepted)
					_ = json.NewEncoder(w).Encode(map[string]any{})
					return
				}
				handleDeleteSuccess()(w, r)
			})

			server := httptest.NewServer(mux)
			serverURL = server.URL
			defer server.Close()

			connection, err := sdk.NewDirectConnection(server.URL)
			require.NoError(t, err)

			c := NewResourceClient(nil, connection, nil)
			err = c.Delete(t.Context(), tt.resourceID)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.False(t, deleteCalled)
				return
			}

			require.NoError(t, err)
			require.True(t, deleteCalled)
			require.Equal(t, tt.wantVersion, gotDeleteVersion)
		})
	}
}

func Test_Delete_UCP_AWSOwnerHeader(t *testing.T) {
	const radiusResourceID = "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/containers/test-container"
	const owner = "recipe;app;env;resource"

	tests := []struct {
		name       string
		id         string
		ctx        func(context.Context) context.Context
		wantHeader string
	}{
		{
			name:       "AWS resource with an owner",
			id:         AWSResourceID,
			ctx:        func(ctx context.Context) context.Context { return WithAWSOwner(ctx, owner) },
			wantHeader: owner,
		},
		{
			name: "AWS resource without an owner",
			id:   AWSResourceID,
			ctx:  func(ctx context.Context) context.Context { return ctx },
		},
		{
			name: "AWS resource with an empty owner",
			id:   AWSResourceID,
			ctx:  func(ctx context.Context) context.Context { return WithAWSOwner(ctx, "") },
		},
		{
			name:       "cloud resource with an owner",
			id:         "/planes/gcp/gcp/projects/p/locations/us-central1/providers/GCP.Storage/Bucket/uploads",
			ctx:        func(ctx context.Context) context.Context { return WithAWSOwner(ctx, owner) },
			wantHeader: owner,
		},
		{
			name: "Radius resource with an owner",
			id:   radiusResourceID,
			ctx:  func(ctx context.Context) context.Context { return WithAWSOwner(ctx, owner) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deletes := 0
			var got []string
			mux := http.NewServeMux()
			mux.HandleFunc("/planes/radius/local/providers/Applications.Core", handleJSONResponse(t, map[string]any{
				"name": "Applications.Core",
				"resourceTypes": map[string]any{
					"containers": map[string]any{
						"apiVersions": map[string]any{
							"2023-10-01-preview": map[string]any{},
						},
					},
				},
			}, http.StatusOK))
			mux.HandleFunc(tt.id, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes++
					got = r.Header.Values(sdkclients.AWSResourceOwnerHeader)
				}
				handleDeleteSuccess()(w, r)
			})

			server := httptest.NewServer(mux)
			defer server.Close()

			connection, err := sdk.NewDirectConnection(server.URL)
			require.NoError(t, err)

			c := NewResourceClient(nil, connection, nil)

			err = c.Delete(tt.ctx(t.Context()), tt.id)
			require.NoError(t, err)
			require.Equal(t, 1, deletes)
			if tt.wantHeader == "" {
				require.Empty(t, got)
			} else {
				require.Equal(t, []string{tt.wantHeader}, got)
			}
		})
	}
}

// Test_Delete_UCP_RecipeOutputDelete checks that a recipe output's DELETE, and
// only the DELETE, carries the held operation's envelope: the API version
// lookup and the poll are sent without it.
func Test_Delete_UCP_RecipeOutputDelete(t *testing.T) {
	const resourceID = "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/containers/made-by-recipe"
	const operationPath = "/planes/radius/local/providers/Applications.Core/locations/global/operationStatuses/op-1"
	op := dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()},
		Attempt:  execution.Attempt{ID: uuid.NewString(), Generation: 2, Proof: strings.Repeat("A", 43)},
	}
	wantEnvelope, err := op.Envelope.MarshalHeader()
	require.NoError(t, err)

	tests := []struct {
		name   string
		ctx    func(context.Context) context.Context
		marked bool
	}{
		{name: "held and marked", ctx: func(ctx context.Context) context.Context {
			return WithRecipeOutputDelete(dataaccess.WithOperation(ctx, op))
		}, marked: true},
		{name: "held, not marked", ctx: func(ctx context.Context) context.Context { return dataaccess.WithOperation(ctx, op) }},
		{name: "marked, not held", ctx: WithRecipeOutputDelete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			envelopes := map[string]string{}
			var mu sync.Mutex
			seen := func(kind string, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				envelopes[kind] = r.Header.Get(execution.EnvelopeHeader)
			}
			var serverURL string
			mux := http.NewServeMux()
			mux.HandleFunc("/planes/radius/local/providers/Applications.Core", func(w http.ResponseWriter, r *http.Request) {
				seen("version", r)
				handleJSONResponse(t, map[string]any{
					"name":          "Applications.Core",
					"resourceTypes": map[string]any{"containers": map[string]any{"apiVersions": map[string]any{"2023-10-01-preview": map[string]any{}}}},
				}, http.StatusOK)(w, r)
			})
			mux.HandleFunc(operationPath, func(w http.ResponseWriter, r *http.Request) {
				seen("poll", r)
				handleJSONResponse(t, map[string]any{"status": "Succeeded"}, http.StatusOK)(w, r)
			})
			mux.HandleFunc(resourceID, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodDelete, r.Method)
				seen("delete", r)
				w.Header().Set("Azure-AsyncOperation", serverURL+operationPath+"?api-version=2023-10-01-preview")
				handleJSONResponse(t, map[string]any{}, http.StatusAccepted)(w, r)
			})
			server := httptest.NewServer(mux)
			serverURL = server.URL
			defer server.Close()

			connection, err := sdk.NewDirectConnection(server.URL)
			require.NoError(t, err)
			require.NoError(t, NewResourceClient(nil, connection, nil).Delete(tt.ctx(t.Context()), resourceID))

			require.Contains(t, envelopes, "poll")
			require.Empty(t, envelopes["version"])
			require.Empty(t, envelopes["poll"])
			if tt.marked {
				require.Equal(t, wantEnvelope, envelopes["delete"])
			} else {
				require.Empty(t, envelopes["delete"])
			}
		})
	}
}

func Test_AWSOwnerFromContext(t *testing.T) {
	require.Empty(t, AWSOwnerFromContext(t.Context()))
	require.Equal(t, "o", AWSOwnerFromContext(WithAWSOwner(t.Context(), "o")))
}

func Test_GetProperties(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(AWSResourceID, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			handleJSONResponse(t, map[string]any{
				"id":         AWSResourceID,
				"name":       "test-stream",
				"type":       "AWS.Kinesis/Streams",
				"properties": map[string]any{"Arn": "arn:aws:kinesis:us-east-1:0000:stream/test-stream", "Name": "test-stream"},
			}, 200)(w, r)
		})

		server := httptest.NewServer(mux)
		defer server.Close()

		connection, err := sdk.NewDirectConnection(server.URL)
		require.NoError(t, err)

		c := NewResourceClient(nil, connection, nil)

		properties, err := c.GetProperties(t.Context(), AWSResourceID)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"Arn": "arn:aws:kinesis:us-east-1:0000:stream/test-stream", "Name": "test-stream"}, properties)
	})

	t.Run("failure - resource not found", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(AWSResourceID, handleNotFound(t))

		server := httptest.NewServer(mux)
		defer server.Close()

		connection, err := sdk.NewDirectConnection(server.URL)
		require.NoError(t, err)

		c := NewResourceClient(nil, connection, nil)

		properties, err := c.GetProperties(t.Context(), AWSResourceID)
		require.Nil(t, properties)
		require.IsType(t, &ResourceError{}, err)
		require.Contains(t, err.Error(), AWSResourceID)
	})

	t.Run("failure - not a UCP resource", func(t *testing.T) {
		c := NewResourceClient(nil, nil, nil)

		properties, err := c.GetProperties(t.Context(), "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/account")
		require.Nil(t, properties)
		require.EqualError(t, err, "resource \"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/account\" is not a UCP resource")
	})

	t.Run("failure - connection has no endpoint", func(t *testing.T) {
		c := NewResourceClient(nil, noEndpointConnection{}, nil)

		properties, err := c.GetProperties(t.Context(), AWSResourceID)
		require.Nil(t, properties)
		require.ErrorContains(t, err, "missing Azure Resource Manager configuration")
	})

	t.Run("failure - invalid resource ID", func(t *testing.T) {
		c := NewResourceClient(nil, nil, nil)

		properties, err := c.GetProperties(t.Context(), "invalid")
		require.Nil(t, properties)
		require.Error(t, err)
	})
}

func Test_GetAWSPropertiesByIdentifier(t *testing.T) {
	collection := strings.TrimSuffix(AWSResourceID, "/"+path.Base(AWSResourceID))

	serve := func(t *testing.T, status int, response string) sdk.Connection {
		mux := http.NewServeMux()
		mux.HandleFunc(collection+"/:get", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.NotEmpty(t, r.URL.Query().Get("api-version"))
			body := map[string]any{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, map[string]any{"name": path.Base(AWSResourceID), "properties": map[string]any{}}, body)
			require.Equal(t, AWSResourceID, r.Header.Get(sdkclients.AWSResourceIDHeader))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(response))
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		connection, err := sdk.NewDirectConnection(server.URL)
		require.NoError(t, err)
		return connection
	}

	t.Run("success", func(t *testing.T) {
		c := NewResourceClient(nil, serve(t, http.StatusOK, `{"id": "x", "properties": {"Arn": "arn:aws:kinesis:us-east-1:0000:stream/test-stream"}}`), nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), AWSResourceID)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"Arn": "arn:aws:kinesis:us-east-1:0000:stream/test-stream"}, properties)
	})

	t.Run("failure - resource not found", func(t *testing.T) {
		c := NewResourceClient(nil, serve(t, http.StatusNotFound, `{"error": {"code": "NotFound", "message": "not found"}}`), nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), AWSResourceID)
		require.Nil(t, properties)
		require.IsType(t, &ResourceError{}, err)
		require.True(t, clientv2.Is404Error(err))
	})

	t.Run("failure - response is not JSON", func(t *testing.T) {
		c := NewResourceClient(nil, serve(t, http.StatusOK, `not json`), nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), AWSResourceID)
		require.Nil(t, properties)
		require.IsType(t, &ResourceError{}, err)
	})

	t.Run("failure - UCP cannot be reached", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		connection, err := sdk.NewDirectConnection(server.URL)
		require.NoError(t, err)
		c := NewResourceClient(nil, connection, nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), AWSResourceID)
		require.Nil(t, properties)
		require.IsType(t, &ResourceError{}, err)
	})

	t.Run("failure - not an AWS resource", func(t *testing.T) {
		c := NewResourceClient(nil, nil, nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c")
		require.Nil(t, properties)
		require.ErrorContains(t, err, "is not an AWS resource")
	})

	t.Run("failure - connection has no endpoint", func(t *testing.T) {
		c := NewResourceClient(nil, noEndpointConnection{}, nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), AWSResourceID)
		require.Nil(t, properties)
		require.ErrorContains(t, err, "missing Azure Resource Manager configuration")
	})

	t.Run("failure - endpoint is not a valid URL", func(t *testing.T) {
		c := NewResourceClient(nil, invalidEndpointConnection{}, nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), AWSResourceID)
		require.Nil(t, properties)
		require.ErrorContains(t, err, "invalid control character")
	})

	t.Run("failure - invalid resource ID", func(t *testing.T) {
		c := NewResourceClient(nil, nil, nil)
		properties, err := c.GetAWSPropertiesByIdentifier(t.Context(), "invalid")
		require.Nil(t, properties)
		require.Error(t, err)
	})
}

// invalidEndpointConnection has an endpoint that is not a valid URL.
type invalidEndpointConnection struct{}

func (invalidEndpointConnection) Client() *http.Client { return http.DefaultClient }
func (invalidEndpointConnection) Endpoint() string     { return "http://bad\x7fhost" }

func newArmOptions(url string) *armauth.ArmConfig {
	return &armauth.ArmConfig{
		ClientOptions: clientv2.Options{
			Cred:    &aztoken.AnonymousCredential{},
			BaseURI: url,
		},
	}
}

func newClientOptions(c *http.Client, url string) *arm.ClientOptions {
	return &arm.ClientOptions{
		Transport: &wrapper{Client: c},
		Cloud: cloud.Configuration{
			Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
				cloud.ResourceManager: {
					Endpoint: url,
					Audience: "https://management.core.windows.net",
				},
			},
		},
		// When updating azcore to 1.11.1 from 1.7.0, we saw that HTTPS check for Authentication was added.
		// Link to the check: https://github.com/Azure/azure-sdk-for-go/blob/main/sdk/azcore/runtime/policy_bearer_token.go#L118
		//
		// This check was failing for ARM requests over HTTP. To fix this, we set InsecureAllowCredentialWithHTTP to true.
		// The reason it was failing is because the ARM requests are made over HTTP and the bearer token is being sent in the header.
		InsecureAllowCredentialWithHTTP: true,
	}
}

func handleDeleteSuccess() func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(204)
	}
}

func handleJSONResponse(t *testing.T, response any, statusCode int) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		b, err := json.Marshal(&response)
		require.NoError(t, err)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		_, err = w.Write(b)
		require.NoError(t, err)
	}
}

func handleNotFound(t *testing.T) func(w http.ResponseWriter, r *http.Request) {
	return handleJSONResponse(t, v1.ErrorResponse{
		Error: &v1.ErrorDetails{
			Code: v1.CodeNotFound,
		},
	}, 404)
}

// wrapper implements the INTERNAL interface that autorest uses for transport :(.
type wrapper struct {
	Client *http.Client
}

// Do is a method that sends an HTTP request and returns an HTTP response and an error if one occurs.
func (w *wrapper) Do(req *http.Request) (*http.Response, error) {
	return w.Client.Do(req)
}

// noEndpointConnection is a UCP connection with no endpoint, which the generated UCP clients reject.
type noEndpointConnection struct{}

func (noEndpointConnection) Client() *http.Client { return http.DefaultClient }

func (noEndpointConnection) Endpoint() string { return "" }
