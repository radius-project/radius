// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"

	pt "github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
	"github.com/stretchr/testify/require"
)

func TestPreflightResolverAzureMetadataExtended(t *testing.T) {
	t.Parallel()
	azureBody := []byte(strings.Replace(string(pfBody("s1")), `"providerconfig":{`,
		`"providerconfig":{"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/Sub/resourceGroups/RG"}},`, 1))
	target := preflight.AzureTarget{
		SubscriptionID: "Sub", ResourceGroupName: "RG", TenantID: "tenant",
		Subscription: preflight.AzureSubscription{ID: "/subscriptions/sub"},
		ResourceGroup: preflight.AzureResourceGroup{
			ID: "/subscriptions/sub/resourceGroups/rg", Name: "rg", Location: "eastus", Type: "Microsoft.Resources/resourceGroups",
		},
	}
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

	other := target
	other.ResourceGroupName = "other"
	for name, lookup := range map[string]AzureMetadata{
		"no lookup":       nil,
		"lookup fails":    &fakeAzureMetadata{err: errors.New("arm unavailable")},
		"another group":   &fakeAzureMetadata{target: other},
		"invalid targets": &fakeAzureMetadata{target: preflight.AzureTarget{SubscriptionID: "Sub", ResourceGroupName: "RG"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := pfEngine(t, pfOperations, nil)
			_, err := pfResolver(t, server, now).WithAzureMetadata(lookup).Expand(allowAzureLookup(t.Context()), pfRequest(azureBody))
			require.Error(t, err)
			require.Empty(t, server.Requests(), "the engine is never asked without the metadata")
			requireAuthorityCode(t, expandError(pfRequest(azureBody), err), v1.CodeAuthorizationUnavailable)
		})
	}

	t.Run("malformed scope", func(t *testing.T) {
		t.Parallel()
		server := pfEngine(t, pfOperations, nil)
		body := []byte(strings.Replace(string(azureBody), "/resourceGroups/RG", "", 1))
		_, err := pfResolver(t, server, now).WithAzureMetadata(&fakeAzureMetadata{target: target}).Expand(allowAzureLookup(t.Context()), pfRequest(body))
		require.ErrorIs(t, err, ErrMalformedDeployment)
		require.Empty(t, server.Requests())
	})

	t.Run("no gate reads nothing", func(t *testing.T) {
		t.Parallel()
		server := pfEngine(t, pfOperations, nil)
		lookup := &fakeAzureMetadata{target: target}
		_, err := pfResolver(t, server, now).WithAzureMetadata(lookup).Expand(t.Context(), pfRequest(azureBody))
		require.ErrorIs(t, err, ErrAzureMetadataUnavailable)
		require.Empty(t, lookup.calls)
		require.Empty(t, server.Requests())
	})

	t.Run("gate denial reads nothing", func(t *testing.T) {
		t.Parallel()
		server := pfEngine(t, pfOperations, nil)
		lookup := &fakeAzureMetadata{target: target}
		denied := deny(v1.CodeAuthorizationFailed, http.MethodPut, "/x", nil)
		gates := 0
		ctx := withAzureLookupGate(t.Context(), func(context.Context) error {
			gates++
			return denied
		})
		_, err := pfResolver(t, server, now).WithAzureMetadata(lookup).Expand(ctx, pfRequest(azureBody))
		require.Equal(t, 1, gates)
		require.Empty(t, lookup.calls)
		require.Empty(t, server.Requests())
		require.Same(t, denied, expandError(pfRequest(azureBody), err))
	})

	// The engine names any further pair it needs; UCP reads each new pair
	// and preflights again with the union, the provider's pair first.
	sequence := func(t *testing.T, responses ...func(http.ResponseWriter, pt.Request)) *pt.Server {
		var mu sync.Mutex
		calls := 0
		return pt.NewServer(t, func(w http.ResponseWriter, req pt.Request) {
			mu.Lock()
			respond := responses[min(calls, len(responses)-1)]
			calls++
			mu.Unlock()
			respond(w, req)
		})
	}
	ok := func(w http.ResponseWriter, req pt.Request) {
		pt.JSON(w, http.StatusOK, pt.Respond(pfDeployment, req.Body, pfOperations()))
	}
	need := func(pairs ...[2]string) func(http.ResponseWriter, pt.Request) {
		return func(w http.ResponseWriter, _ pt.Request) { pt.AzureMetadataRequired(w, pairs...) }
	}
	header := func(t *testing.T, pairs ...[2]string) string {
		var targets []preflight.AzureTarget
		for _, pair := range pairs {
			target, err := azureLookup{}.Lookup(t.Context(), pair[0], pair[1])
			require.NoError(t, err)
			targets = append(targets, target)
		}
		value, err := preflight.EncodeAzureMetadata(targets...)
		require.NoError(t, err)
		return value
	}

	t.Run("retries with the pairs the engine requires", func(t *testing.T) {
		t.Parallel()
		server := sequence(t, need([2]string{"Sub", "RG"}, [2]string{"Sub2", "RG2"}), ok)
		lookup := &recordingLookup{}
		gates := 0
		ctx := withAzureLookupGate(t.Context(), func(context.Context) error { gates++; return nil })
		plan, err := pfResolver(t, server, now).WithAzureMetadata(lookup).Expand(ctx, pfRequest(azureBody))
		require.NoError(t, err)
		require.Equal(t, 1, gates, "the caller is authorized once")
		require.Equal(t, [][2]string{{"Sub", "RG"}, {"Sub2", "RG2"}}, lookup.calls, "a pair already sent is not read again")
		requests := server.Requests()
		require.Len(t, requests, 2)
		require.Equal(t, []string{header(t, [2]string{"Sub", "RG"})}, requests[0].AzureMetadata)
		require.Equal(t, []string{header(t, [2]string{"Sub", "RG"}, [2]string{"Sub2", "RG2"})}, requests[1].AzureMetadata)
		require.Equal(t, "/planes/azure/azure/subscriptions/sub/resourcegroups/rg", plan.AzureScope)
	})

	t.Run("a deployment without an Azure provider can require a pair", func(t *testing.T) {
		t.Parallel()
		server := sequence(t, need([2]string{"S", "R"}), ok)
		lookup := &recordingLookup{}
		plan, err := pfResolver(t, server, now).WithAzureMetadata(lookup).Expand(allowAzureLookup(t.Context()), pfRequest(pfBody("s1")))
		require.NoError(t, err)
		require.Equal(t, [][2]string{{"S", "R"}}, lookup.calls)
		requests := server.Requests()
		require.Nil(t, requests[0].AzureMetadata)
		require.Equal(t, []string{header(t, [2]string{"S", "R"})}, requests[1].AzureMetadata)
		require.Empty(t, plan.AzureScope)
	})

	for name, tc := range map[string]struct {
		server   func(t *testing.T) *pt.Server
		lookup   AzureMetadata
		body     []byte
		requests int
	}{
		"no new pair": {
			server: func(t *testing.T) *pt.Server { return sequence(t, need([2]string{"sub", "rg"})) }, lookup: &recordingLookup{},
			body: azureBody, requests: 1,
		},
		"rounds are bounded": {
			server: func(t *testing.T) *pt.Server {
				n := 0
				var mu sync.Mutex
				return pt.NewServer(t, func(w http.ResponseWriter, _ pt.Request) {
					mu.Lock()
					n++
					group := fmt.Sprintf("rg%d", n)
					mu.Unlock()
					pt.AzureMetadataRequired(w, [2]string{"sub", group})
				})
			},
			lookup: &recordingLookup{}, body: azureBody, requests: 4,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := tc.server(t)
			r := pfResolver(t, server, now)
			if tc.lookup != nil {
				r = r.WithAzureMetadata(tc.lookup)
			}
			_, err := r.Expand(allowAzureLookup(t.Context()), pfRequest(tc.body))
			require.ErrorIs(t, err, ErrAzureMetadataUnavailable)
			require.Len(t, server.Requests(), tc.requests)
			requireAuthorityCode(t, expandError(pfRequest(tc.body), err), v1.CodeAuthorizationUnavailable)
		})
	}
}
