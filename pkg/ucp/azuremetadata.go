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
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armsubscriptions/v2"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"

	azcred "github.com/radius-project/radius/pkg/azure/credential"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/sdk"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

// errAzureMetadataNotReady is returned by a lookup made before UCP's
// connection is bound, so such a lookup fails closed.
var errAzureMetadataNotReady = errors.New("the Azure metadata lookup is not available")

// newAzureMetadata returns the lookup that reads Azure metadata for
// preflight with the Azure credential registered in UCP, or nil when UCP is
// not configured to use registered credentials; then a deployment that names
// an Azure resource group is denied before preflight. The lookup fails until
// bind gives it UCP's connection.
func newAzureMetadata(config *Config) *lazyAzureMetadata {
	if config.Authorization.EffectiveMode() == authz.ModeOff || config.Identity.AuthMethod != AuthUCPCredential {
		return nil
	}
	return &lazyAzureMetadata{}
}

// lazyAzureMetadata lets the execution runtime be built before UCP's
// connection exists. Startup binds the connection exactly once.
type lazyAzureMetadata struct {
	mu     sync.RWMutex
	lookup execution.AzureMetadata
	bound  bool
}

var _ execution.AzureMetadata = (*lazyAzureMetadata)(nil)

// bind builds the lookup from the Azure credential registered in UCP. It
// fails if called more than once.
func (l *lazyAzureMetadata) bind(secrets *secretprovider.SecretProvider, connection sdk.Connection) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bound {
		return errors.New("the Azure metadata lookup is already bound")
	}
	l.bound = true
	provider, err := sdk_cred.NewAzureCredentialProvider(secrets, connection, &aztoken.AnonymousCredential{})
	if err != nil {
		return err
	}
	credential, err := azcred.NewUCPCredential(azcred.UCPCredentialOptions{Provider: provider})
	if err != nil {
		return err
	}
	l.lookup = &azureMetadata{credential: credential}
	return nil
}

// Lookup reads the metadata with the bound lookup, or fails closed before bind.
func (l *lazyAzureMetadata) Lookup(ctx context.Context, subscriptionID, resourceGroupName string) (preflight.AzureTarget, error) {
	l.mu.RLock()
	lookup := l.lookup
	l.mu.RUnlock()
	if lookup == nil {
		return preflight.AzureTarget{}, errAzureMetadataNotReady
	}
	return lookup.Lookup(ctx, subscriptionID, resourceGroupName)
}

// azureMetadata reads a subscription and resource group from ARM with the
// credential registered for Azure in UCP.
type azureMetadata struct {
	credential azcore.TokenCredential
	options    *arm.ClientOptions
}

var _ execution.AzureMetadata = (*azureMetadata)(nil)

// Lookup returns the metadata the deployment engine builds from ARM's
// subscription and resource group, keeping the names the deployment
// requested. Any missing value is an error, so a preflight never runs on
// partial metadata.
func (m *azureMetadata) Lookup(ctx context.Context, subscriptionID, resourceGroupName string) (preflight.AzureTarget, error) {
	subscriptions, err := armsubscriptions.NewClient(m.credential, m.options)
	if err != nil {
		return preflight.AzureTarget{}, err
	}
	subscription, err := subscriptions.Get(ctx, subscriptionID, nil)
	if err != nil {
		return preflight.AzureTarget{}, fmt.Errorf("reading the Azure subscription: %w", err)
	}
	groups, err := armresources.NewResourceGroupsClient(subscriptionID, m.credential, m.options)
	if err != nil {
		return preflight.AzureTarget{}, err
	}
	group, err := groups.Get(ctx, resourceGroupName, nil)
	if err != nil {
		return preflight.AzureTarget{}, fmt.Errorf("reading the Azure resource group: %w", err)
	}
	if subscription.TenantID == nil || subscription.ID == nil || group.ID == nil || group.Name == nil || group.Location == nil || group.Type == nil {
		return preflight.AzureTarget{}, errors.New("ARM returned incomplete subscription or resource group metadata")
	}
	var tags map[string]string
	if group.Tags != nil {
		tags = make(map[string]string, len(group.Tags))
		for key, value := range group.Tags {
			if value == nil {
				return preflight.AzureTarget{}, errors.New("ARM returned a resource group tag with no value")
			}
			tags[key] = *value
		}
	}
	return preflight.AzureTarget{
		SubscriptionID:    subscriptionID,
		ResourceGroupName: resourceGroupName,
		TenantID:          strings.ToLower(*subscription.TenantID),
		Subscription:      preflight.AzureSubscription{ID: *subscription.ID, DisplayName: subscription.DisplayName},
		ResourceGroup: preflight.AzureResourceGroup{
			ID: *group.ID, Name: *group.Name, Location: *group.Location,
			ManagedBy: group.ManagedBy, Tags: tags, Type: *group.Type,
		},
	}, nil
}
