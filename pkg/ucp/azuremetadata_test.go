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

package ucp

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

type armResponses map[string]string

func (r armResponses) Do(req *http.Request) (*http.Response, error) {
	body, ok := r[req.URL.Path]
	status := http.StatusOK
	if !ok {
		status, body = http.StatusNotFound, `{"error":{"code":"NotFound","message":"not found"}}`
	}
	return &http.Response{
		StatusCode: status, Request: req, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}},
	}, nil
}

type staticToken struct{}

func (staticToken) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestAzureMetadataLookup(t *testing.T) {
	t.Parallel()
	const (
		subscription = `{"id":"/subscriptions/sub","subscriptionId":"sub","tenantId":"TENANT","displayName":"Dev"}`
		group        = `{"id":"/subscriptions/sub/resourceGroups/RG","name":"RG","location":"eastus","managedBy":"owner",` +
			`"tags":{"team":"a"},"type":"Microsoft.Resources/resourceGroups"}`
	)
	lookup := func(responses armResponses) (preflight.AzureTarget, error) {
		m := &azureMetadata{credential: staticToken{}, options: &arm.ClientOptions{ClientOptions: policy.ClientOptions{
			Transport: responses, Retry: policy.RetryOptions{MaxRetries: -1},
		}}}
		return m.Lookup(t.Context(), "sub", "rg")
	}

	target, err := lookup(armResponses{"/subscriptions/sub": subscription, "/subscriptions/sub/resourcegroups/rg": group})
	require.NoError(t, err)
	display, owner := "Dev", "owner"
	require.Equal(t, preflight.AzureTarget{
		SubscriptionID: "sub", ResourceGroupName: "rg", TenantID: "tenant",
		Subscription: preflight.AzureSubscription{ID: "/subscriptions/sub", DisplayName: &display},
		ResourceGroup: preflight.AzureResourceGroup{
			ID: "/subscriptions/sub/resourceGroups/RG", Name: "RG", Location: "eastus", ManagedBy: &owner,
			Tags: map[string]string{"team": "a"}, Type: "Microsoft.Resources/resourceGroups",
		},
	}, target)
	_, err = preflight.EncodeAzureMetadata(target)
	require.NoError(t, err)

	for name, responses := range map[string]armResponses{
		"no subscription": {"/subscriptions/sub/resourcegroups/rg": group},
		"no group":        {"/subscriptions/sub": subscription},
		"no tenant": {
			"/subscriptions/sub": `{"id":"/subscriptions/sub"}`, "/subscriptions/sub/resourcegroups/rg": group,
		},
		"null tag": {
			"/subscriptions/sub":                   subscription,
			"/subscriptions/sub/resourcegroups/rg": strings.Replace(group, `"a"`, `null`, 1),
		},
	} {
		_, err := lookup(responses)
		require.Error(t, err, name)
	}
}

func TestNewAzureMetadata(t *testing.T) {
	t.Parallel()
	enforce := authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"}
	for name, config := range map[string]*Config{
		"off":                      {Identity: IdentityConfig{AuthMethod: AuthUCPCredential}},
		"no registered credential": {Authorization: enforce},
	} {
		require.Nil(t, newAzureMetadata(config), name)
	}

	lookup := newAzureMetadata(&Config{Authorization: enforce, Identity: IdentityConfig{AuthMethod: AuthUCPCredential}})
	require.NotNil(t, lookup)
	target, err := lookup.Lookup(t.Context(), "sub", "rg")
	require.ErrorIs(t, err, errAzureMetadataNotReady, "a lookup before bind fails closed")
	require.Zero(t, target)
}
