// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"sync"

	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

// azureLookup answers any lookup with the metadata ARM would return.
type azureLookup struct{}

func (azureLookup) Lookup(_ context.Context, subscriptionID, resourceGroupName string) (preflight.AzureTarget, error) {
	return preflight.AzureTarget{
		SubscriptionID: subscriptionID, ResourceGroupName: resourceGroupName, TenantID: "tenant",
		Subscription: preflight.AzureSubscription{ID: "/subscriptions/" + subscriptionID},
		ResourceGroup: preflight.AzureResourceGroup{
			ID: "/subscriptions/" + subscriptionID + "/resourceGroups/" + resourceGroupName, Name: resourceGroupName,
			Location: "eastus", Type: "Microsoft.Resources/resourceGroups",
		},
	}, nil
}

// recordingLookup answers like azureLookup and records each pair it reads.
type recordingLookup struct {
	mu    sync.Mutex
	calls [][2]string
}

func (r *recordingLookup) Lookup(ctx context.Context, subscriptionID, resourceGroupName string) (preflight.AzureTarget, error) {
	r.mu.Lock()
	r.calls = append(r.calls, [2]string{subscriptionID, resourceGroupName})
	r.mu.Unlock()
	return azureLookup{}.Lookup(ctx, subscriptionID, resourceGroupName)
}
