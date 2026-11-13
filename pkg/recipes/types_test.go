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

package recipes

import (
	"encoding/json"
	"strings"
	"testing"

	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/stretchr/testify/require"
)

func TestConnectedResource_JSONIncludesManagedSecretReferences(t *testing.T) {
	resource := ConnectedResource{
		ID:   "resource-id",
		Name: "resource-name",
		Type: "Applications.Test/resources",
		Properties: map[string]any{
			"host": "example.com",
		},
		Secrets: map[string]rpv1.ManagedSecretReference{
			"url": {Source: "secret-id", Key: "url"},
		},
	}

	data, err := json.Marshal(resource)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"id":"resource-id",
		"name":"resource-name",
		"type":"Applications.Test/resources",
		"properties":{"host":"example.com"},
		"secrets":{"url":{"source":"secret-id","key":"url"}}
	}`, string(data))
}

func TestRecipeOutput_PrepareRecipeResponse(t *testing.T) {
	tests := []struct {
		desc        string
		result      map[string]any
		recipe      rpv1.RecipeStatus
		expectedErr bool
	}{
		{
			desc: "all valid result values",
			result: map[string]any{
				"values": map[string]any{
					"host": "testhost",
					"port": float64(6379),
				},
				"secrets": map[string]any{
					"connectionString": "testConnectionString",
				},
				"resources": []string{"outputResourceId1"},
			},
		},
		{
			desc:   "empty result",
			result: map[string]any{},
		},
		{
			desc: "invalid field",
			result: map[string]any{
				"invalid": "invalid-field",
			},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ro := &RecipeOutput{}
			if !tt.expectedErr {
				err := ro.PrepareRecipeResponse(tt.result)
				require.NoError(t, err)

				if tt.result["values"] != nil {
					require.Equal(t, tt.result["values"], ro.Values)
					require.Equal(t, tt.result["secrets"], ro.Secrets)
					require.Equal(t, tt.result["resources"], ro.Resources)
				} else {
					require.Equal(t, map[string]any{}, ro.Values)
					require.Equal(t, map[string]any{}, ro.Secrets)
					require.Equal(t, []string{}, ro.Resources)
				}
			} else {
				err := ro.PrepareRecipeResponse(tt.result)
				require.Error(t, err)
				require.Equal(t, "json: unknown field \"invalid\"", err.Error())
			}
		})
	}
}

func TestRecipeOutput_PrepareRecipeResponse_RejectsProviderResourceIDs(t *testing.T) {
	ro := &RecipeOutput{}
	err := ro.PrepareRecipeResponse(map[string]any{
		"resources":           []string{"outputResourceId1"},
		"providerResourceIDs": map[string]any{"outputresourceid1": "arn:aws:s3:::my-bucket"},
	})
	require.EqualError(t, err, "json: unknown field \"providerResourceIDs\"")
	require.Empty(t, ro.ProviderResourceIDs)
}

func TestRecipeOutput_PrepareRecipeResponse_RejectsUndeletedResources(t *testing.T) {
	ro := &RecipeOutput{}
	err := ro.PrepareRecipeResponse(map[string]any{
		"resources":          []string{"outputResourceId1"},
		"undeletedResources": []string{"outputResourceId2"},
	})
	require.EqualError(t, err, "json: unknown field \"undeletedResources\"")
	require.Empty(t, ro.UndeletedResources)
}

func TestRecipeOutputDelegatedRevisions(t *testing.T) {
	t.Parallel()
	const id = "/planes/radius/local/resourceGroups/rg/providers/Radius.Compute/routes/route"
	incoming := []IncomingReference{{ID: id, Type: "Radius.Compute/routes", APIVersion: "2025-08-01-preview", Revision: "revision-1", Properties: map[string]any{}}}
	valid := DelegatedOutput{ID: id, Revision: "revision-1", Values: map[string]any{"listener": "endpoint"}}
	for _, tt := range []struct {
		name    string
		outputs []DelegatedOutput
		error   string
	}{
		{"matching", []DelegatedOutput{valid}, ""},
		{"missing", nil, "missing delegated outputs"},
		{"duplicate", []DelegatedOutput{valid, valid}, "duplicate Radius resource ID"},
		{"stale revision", []DelegatedOutput{{ID: id, Revision: "revision-0", Values: valid.Values}}, "desired-state revision"},
		{"unexpected resource", []DelegatedOutput{{ID: id + "-other", Revision: valid.Revision, Values: valid.Values}}, "does not identify"},
		{"null values", []DelegatedOutput{{ID: id, Revision: valid.Revision}}, "computed values object"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			output := RecipeOutput{DelegatedOutputs: tt.outputs}
			err := output.ValidateDelegatedOutputs(incoming)
			if tt.error == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.error)
			}
		})
	}
	for _, extra := range []string{"", `,"resources":["native-id"]`, `,"secrets":{"password":"private-value"}`} {
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(`{"delegatedOutputs":[{"id":"`+id+`","revision":"revision-1","values":{}`+extra+`}]}`), &result))
		var output RecipeOutput
		err := output.PrepareRecipeResponse(result)
		if extra != "" {
			require.ErrorContains(t, err, "unknown field")
		} else {
			require.NoError(t, err)
			require.NoError(t, output.ValidateDelegatedOutputs(incoming))
			require.Empty(t, output.Resources)
		}
	}
}

func TestRecipeOutput_ProviderResourceID(t *testing.T) {
	id := "/planes/aws/aws/accounts/123456789012/regions/global/providers/AWS.S3/Bucket/my-bucket"
	ro := &RecipeOutput{}
	require.Empty(t, ro.ProviderResourceID(id))

	ro.SetProviderResourceID(id, "arn:aws:s3:::my-bucket")
	require.Equal(t, "arn:aws:s3:::my-bucket", ro.ProviderResourceID(id))
	require.Empty(t, ro.ProviderResourceID(strings.ToUpper(id)), "IDs that differ by case can be different AWS resources")
	require.Empty(t, ro.ProviderResourceID("/planes/aws/aws/accounts/123456789012/regions/global/providers/AWS.S3/Bucket/other"))
}
