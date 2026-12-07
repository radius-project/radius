// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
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

// The engine's 400 AzureMetadataRequired names the pairs it needs; anything
// that does not match the agreed shape exactly is an ordinary rejection.
func TestClientPreflightAzureMetadataRequired(t *testing.T) {
	t.Parallel()
	required := func(info string) string {
		return `{"error":{"code":"InvalidDeployment","message":"m","details":[{"code":"AzureMetadataRequired","message":"m",` +
			`"additionalInfo":[{"type":"RadiusAzureMetadataTargets","info":` + info + `}]}]}}`
	}
	preflightWith := func(t *testing.T, status int, response string) error {
		server := preflighttest.NewServer(t, func(w http.ResponseWriter, _ preflighttest.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(response))
		})
		client, err := preflight.NewClient(server.URL, http.DefaultTransport, 0)
		require.NoError(t, err)
		_, err = client.Preflight(t.Context(), deploymentPath, body("s1", "v"), nil)
		return err
	}

	err := preflightWith(t, http.StatusBadRequest, required(
		`{"version":1,"targets":[{"subscriptionId":"S1","resourceGroupName":"R1"},{"subscriptionId":"s2","resourceGroupName":"r2"}]}`))
	var needed *preflight.AzureMetadataRequiredError
	require.ErrorAs(t, err, &needed)
	require.Equal(t, []preflight.AzureScope{{SubscriptionID: "S1", ResourceGroupName: "R1"}, {SubscriptionID: "s2", ResourceGroupName: "r2"}}, needed.Targets)

	other := `{"type":"Other","info":{}},`
	many := make([]string, 17)
	for i := range many {
		many[i] = `{"subscriptionId":"s","resourceGroupName":"r` + strconv.Itoa(i) + `"}`
	}
	for name, tc := range map[string]struct {
		status   int
		response string
	}{
		"other status":     {http.StatusConflict, required(`{"version":1,"targets":[{"subscriptionId":"s","resourceGroupName":"r"}]}`)},
		"other version":    {http.StatusBadRequest, required(`{"version":2,"targets":[{"subscriptionId":"s","resourceGroupName":"r"}]}`)},
		"no targets":       {http.StatusBadRequest, required(`{"version":1,"targets":[]}`)},
		"blank group":      {http.StatusBadRequest, required(`{"version":1,"targets":[{"subscriptionId":"s","resourceGroupName":""}]}`)},
		"path in sub":      {http.StatusBadRequest, required(`{"version":1,"targets":[{"subscriptionId":"../s","resourceGroupName":"r"}]}`)},
		"unknown field":    {http.StatusBadRequest, required(`{"version":1,"targets":[{"subscriptionId":"s","resourceGroupName":"r","x":1}]}`)},
		"too many targets": {http.StatusBadRequest, required(`{"version":1,"targets":[` + strings.Join(many, ",") + `]}`)},
		"not JSON":         {http.StatusBadRequest, `{`},
		"other info type":  {http.StatusBadRequest, strings.Replace(required(`{}`), "RadiusAzureMetadataTargets", "Other", 1)},
		"two target infos": {http.StatusBadRequest, strings.Replace(required(`{"version":1,"targets":[{"subscriptionId":"s","resourceGroupName":"r"}]}`), `"additionalInfo":[`, `"additionalInfo":[{"type":"RadiusAzureMetadataTargets","info":{"version":1,"targets":[{"subscriptionId":"a","resourceGroupName":"b"}]}},`, 1)},
		"not first detail": {http.StatusBadRequest, strings.Replace(required(`{"version":1,"targets":[{"subscriptionId":"s","resourceGroupName":"r"}]}`), `"details":[`, `"details":[{"code":"Invalid"},`, 1)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := preflightWith(t, tc.status, tc.response)
			require.Error(t, err)
			require.False(t, errors.As(err, new(*preflight.AzureMetadataRequiredError)), err)
			var rejected *preflight.RejectedError
			require.ErrorAs(t, err, &rejected)
		})
	}

	// Other additionalInfo entries are ignored.
	err = preflightWith(t, http.StatusBadRequest, strings.Replace(required(`{"version":1,"targets":[{"subscriptionId":"s","resourceGroupName":"r"}]}`),
		`"additionalInfo":[`, `"additionalInfo":[`+other, 1))
	require.ErrorAs(t, err, &needed)
	require.Equal(t, []preflight.AzureScope{{SubscriptionID: "s", ResourceGroupName: "r"}}, needed.Targets)
}

func TestParseInputAzureScope(t *testing.T) {
	t.Parallel()
	deployment := func(providerConfig string) []byte {
		return []byte(`{"properties":{"mode":"Incremental","template":{},"providerConfig":` + providerConfig + `}}`)
	}
	radius := `"radius":{"type":"Radius","value":{"scope":"/planes/radius/local/resourceGroups/rg"}}`
	for name, tc := range map[string]struct {
		config string
		want   *preflight.AzureScope
	}{
		"resource group": {
			config: `{` + radius + `,"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/sub/resourceGroups/rg"}}}`,
			want:   &preflight.AzureScope{SubscriptionID: "sub", ResourceGroupName: "rg"},
		},
		"any key and case": {
			config: `{"cloud":{"Type":"azureresourcemanager","Value":{"Scope":"//SUBSCRIPTIONS/sub//resourcegroups/RG/"}}}`,
			want:   &preflight.AzureScope{SubscriptionID: "sub", ResourceGroupName: "RG"},
		},
		"radius only":  {config: `{` + radius + `}`},
		"absent":       {config: `null`},
		"no value":     {config: `{"az":{"type":"AzureResourceManager"}}`},
		"blank scope":  {config: `{"az":{"type":"AzureResourceManager","value":{"scope":"  "}}}`},
		"null scope":   {config: `{"az":{"type":"AzureResourceManager","value":{"scope":null}}}`},
		"other entity": {config: `{"az":"AzureResourceManager"}`},
	} {
		input, err := preflight.ParseInput(deployment(tc.config))
		require.NoError(t, err, name)
		require.Equal(t, tc.want, input.Azure, name)
	}
	for name, config := range map[string]string{
		"subscription only":  `{"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/sub"}}}`,
		"wrong segment":      `{"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/sub/groups/rg"}}}`,
		"blank group":        `{"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/sub/resourceGroups/ /"}}}`,
		"scope not a string": `{"az":{"type":"AzureResourceManager","value":{"scope":1}}}`,
		"case duplicate scope": `{"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/a/resourceGroups/b",` +
			`"Scope":"/subscriptions/c/resourceGroups/d"}}}`,
		"two providers": `{"a":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/a/resourceGroups/b"}},` +
			`"b":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/a/resourceGroups/b"}}}`,
		"not an object": `[]`,
	} {
		_, err := preflight.ParseInput(deployment(config))
		require.Error(t, err, name)
	}
}
