// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight_test

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
	"github.com/stretchr/testify/require"
)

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

func TestParseInputAWSScope(t *testing.T) {
	t.Parallel()
	deployment := func(providerConfig string) []byte {
		return []byte(`{"properties":{"mode":"Incremental","template":{},"providerConfig":` + providerConfig + `}}`)
	}
	for name, tc := range map[string]struct {
		config string
		want   string
	}{
		"scope":       {config: `{"aws":{"type":"AWS","value":{"scope":"/planes/aws/aws/accounts/123456789012/regions/us-west-2"}}}`, want: "/planes/aws/aws/accounts/123456789012/regions/us-west-2"},
		"any case":    {config: `{"x":{"Type":"aws","Value":{"Scope":"/Planes/AWS/aws/Accounts/123456789012/Regions/US-WEST-2/"}}}`, want: "/planes/aws/aws/accounts/123456789012/regions/us-west-2"},
		"absent":      {config: `null`},
		"azure only":  {config: `{"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/s/resourceGroups/r"}}}`},
		"blank scope": {config: `{"aws":{"type":"AWS","value":{"scope":""}}}`},
	} {
		input, err := preflight.ParseInput(deployment(tc.config))
		require.NoError(t, err, name)
		require.Equal(t, tc.want, input.AWS, name)
	}
	for name, config := range map[string]string{
		"no region":     `{"aws":{"type":"AWS","value":{"scope":"/planes/aws/aws/accounts/123456789012"}}}`,
		"other plane":   `{"aws":{"type":"AWS","value":{"scope":"/planes/radius/local/accounts/a/regions/r"}}}`,
		"two providers": `{"a":{"type":"AWS","value":{"scope":"/planes/aws/aws/accounts/1/regions/r"}},"b":{"type":"AWS","value":{"scope":"/planes/aws/aws/accounts/1/regions/r"}}}`,
	} {
		_, err := preflight.ParseInput(deployment(config))
		require.Error(t, err, name)
	}
}
