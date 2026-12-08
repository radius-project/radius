// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
)

func azureTarget() preflight.AzureTarget {
	name := "Dev"
	return preflight.AzureTarget{
		SubscriptionID: "sub", ResourceGroupName: "rg", TenantID: "tenant",
		Subscription: preflight.AzureSubscription{ID: "/subscriptions/sub", DisplayName: &name},
		ResourceGroup: preflight.AzureResourceGroup{
			ID: "/subscriptions/sub/resourceGroups/RG", Name: "RG", Location: "eastus",
			Tags: map[string]string{"z": "1", "a": "2"}, Type: "Microsoft.Resources/resourceGroups",
		},
	}
}

func TestEncodeAzureMetadata(t *testing.T) {
	t.Parallel()
	value, err := preflight.EncodeAzureMetadata(azureTarget())
	require.NoError(t, err)
	require.NotContains(t, value, "=")
	data, err := base64.RawURLEncoding.DecodeString(value)
	require.NoError(t, err)
	require.JSONEq(t, `{"version":1,"targets":[{"subscriptionId":"sub","resourceGroupName":"rg","tenantId":"tenant",`+
		`"subscription":{"id":"/subscriptions/sub","displayName":"Dev"},`+
		`"resourceGroup":{"id":"/subscriptions/sub/resourceGroups/RG","name":"RG","location":"eastus","managedBy":null,`+
		`"tags":{"a":"2","z":"1"},"type":"Microsoft.Resources/resourceGroups"}}]}`, string(data))

	// Several targets are sent in order, in one value.
	other := azureTarget()
	other.SubscriptionID, other.ResourceGroupName = "sub2", "rg2"
	other.Subscription.ID, other.ResourceGroup.ID, other.ResourceGroup.Name = "/subscriptions/sub2", "/subscriptions/sub2/resourceGroups/rg2", "rg2"
	value, err = preflight.EncodeAzureMetadata(azureTarget(), other)
	require.NoError(t, err)
	data, err = base64.RawURLEncoding.DecodeString(value)
	require.NoError(t, err)
	var decoded struct {
		Version int                     `json:"version"`
		Targets []preflight.AzureTarget `json:"targets"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, 1, decoded.Version)
	require.Equal(t, []preflight.AzureTarget{azureTarget(), other}, decoded.Targets)
}

func TestEncodeAzureMetadataRejects(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*preflight.AzureTarget){
		"no tenant":             func(t *preflight.AzureTarget) { t.TenantID = "" },
		"other subscription id": func(t *preflight.AzureTarget) { t.Subscription.ID = "/subscriptions/other" },
		"other group id":        func(t *preflight.AzureTarget) { t.ResourceGroup.ID = "/subscriptions/sub/resourceGroups/other" },
		"other group name":      func(t *preflight.AzureTarget) { t.ResourceGroup.Name = "other" },
		"other type":            func(t *preflight.AzureTarget) { t.ResourceGroup.Type = "Microsoft.Resources/deployments" },
		"too large": func(t *preflight.AzureTarget) {
			t.ResourceGroup.Tags = map[string]string{"t": strings.Repeat("x", 64*1024)}
		},
	}
	for name, mutate := range cases {
		target := azureTarget()
		mutate(&target)
		_, err := preflight.EncodeAzureMetadata(target)
		require.Error(t, err, name)
	}
	_, err := preflight.EncodeAzureMetadata()
	require.Error(t, err, "no targets")
	duplicate := azureTarget()
	duplicate.SubscriptionID, duplicate.ResourceGroupName = "SUB", "RG"
	_, err = preflight.EncodeAzureMetadata(azureTarget(), duplicate)
	require.Error(t, err, "the engine rejects a pair given twice")
}

func TestClientPreflightAzureMetadata(t *testing.T) {
	t.Parallel()
	server := preflighttest.NewServer(t, func(w http.ResponseWriter, req preflighttest.Request) {
		preflighttest.JSON(w, http.StatusOK, preflighttest.Respond(deploymentPath, req.Body, []preflighttest.Operation{
			preflighttest.Op(preflight.KindWrite, container),
		}))
	})
	client, err := preflight.NewClient(server.URL, http.DefaultTransport, 0)
	require.NoError(t, err)
	target := azureTarget()
	_, err = client.Preflight(t.Context(), deploymentPath, body("s1", "v"), []preflight.AzureTarget{target})
	require.NoError(t, err)
	want, err := preflight.EncodeAzureMetadata(target)
	require.NoError(t, err)
	require.Equal(t, []string{want}, server.Requests()[0].AzureMetadata)

	_, err = client.Preflight(t.Context(), deploymentPath, body("s1", "v"), nil)
	require.NoError(t, err)
	require.Nil(t, server.Requests()[1].AzureMetadata, "no targets sends no header")

	target.TenantID = ""
	_, err = client.Preflight(t.Context(), deploymentPath, body("s1", "v"), []preflight.AzureTarget{target})
	require.Error(t, err)
	require.Len(t, server.Requests(), 2, "invalid metadata is never sent")
}
