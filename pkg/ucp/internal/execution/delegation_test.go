// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/delegation"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	pt "github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

const (
	groupEnv      = pfScope + "/providers/Radius.Core/environments/demo"
	groupApp      = pfScope + "/providers/Radius.Core/applications/album"
	groupPack     = pfScope + "/providers/Radius.Core/recipePacks/storage"
	bucketID      = pfScope + "/providers/Test.Storage/buckets/images"
	createID      = pfScope + "/providers/Test.Storage/notifications/created"
	removeID      = pfScope + "/providers/Test.Storage/notifications/removed"
	groupEnvBody  = `{"properties":{"recipePacks":["` + groupPack + `"]}}`
	groupPackBody = `{"properties":{"recipes":{
		"Test.Storage/buckets":{"kind":"bicep","source":"buckets","acceptsDelegationFrom":["Test.Storage/notifications"]},
		"Test.Storage/notifications":{"kind":"terraform","source":"standalone",
			"delegateWhen":{"property":"mode","equals":"embedded","delegatesTo":"Test.Storage/buckets"}}
	}}}`
)

type groupRegistry map[string]string

func (r groupRegistry) DelegationMetadata(_ context.Context, id string) ([]byte, error) {
	if body, ok := r[id]; ok {
		return []byte(body), nil
	}
	return nil, &database.ErrNotFound{ID: id}
}

func (r groupRegistry) DelegationSchema(_ context.Context, id resources.ID, version string) (map[string]any, error) {
	if version != "2025-08-01-preview" {
		return nil, &database.ErrNotFound{ID: id.String()}
	}
	return map[string]any{"type": "object", "properties": map[string]any{
		"mode":    map[string]any{"type": "string"},
		"bucket":  map[string]any{"type": "string", "x-radius-resource-reference": "Test.Storage/buckets"},
		"buckets": map[string]any{"type": "array", "items": map[string]any{"type": "string", "x-radius-resource-reference": "Test.Storage/buckets"}},
	}}, nil
}

func groupOperations() []pt.Operation {
	var ops []pt.Operation
	for _, item := range []struct{ name, id, props string }{
		{"images", bucketID, `,"versioned":true`},
		{"created", createID, `,"mode":"embedded","bucket":"` + bucketID + `","event":"ObjectCreated"`},
		{"removed", removeID, `,"mode":"embedded","bucket":"` + bucketID + `","event":"ObjectRemoved"`},
		{"audit", pfScope + "/providers/Test.Storage/notifications/audit", `,"mode":"independent","buckets":["` + bucketID + `","` + bucketID + `-other"]`},
	} {
		op := pt.Op(preflight.KindWrite, item.id).WithBody(`{"name":"` + item.name + `","properties":{"environment":"` + groupEnv + `","application":"` + groupApp + `"` + item.props + `}}`)
		op.SymbolicName, op.Extension, op.APIVersion = str(item.name), str("Radius"), str("2025-08-01-preview")
		ops = append(ops, op)
	}
	return ops
}

func notificationDeployment(t *testing.T) []byte {
	t.Helper()
	declarations := map[string]any{}
	for _, op := range groupOperations() {
		var resource map[string]any
		require.NoError(t, json.Unmarshal(op.Body.Content, &resource))
		properties := resource["properties"].(map[string]any)
		properties["environment"] = "[parameters('environment')]"
		entry := map[string]any{"type": *op.Type + "@" + *op.APIVersion, "properties": resource, "import": "storage"}
		if properties["mode"] == "embedded" {
			properties["mode"] = "[parameters('delivery')]"
			properties["bucket"] = "[reference('images').id]"
			entry["dependsOn"] = []string{"images"}
		}
		declarations[*op.SymbolicName] = entry
	}
	body, err := json.Marshal(map[string]any{"properties": map[string]any{
		"mode": "Incremental", "parameters": map[string]any{
			"environment": map[string]any{"value": groupEnv}, "delivery": map[string]any{"value": "embedded"},
		},
		"template": map[string]any{
			"imports":   map[string]any{"storage": map[string]any{"provider": "radiusTestStorage"}},
			"resources": declarations, "parameters": map[string]any{
				"environment": map[string]any{"type": "string"}, "delivery": map[string]any{"type": "string"},
			},
			"outputs": map[string]any{"id": map[string]any{"type": "string", "value": "[reference('created').id]"}},
		},
	}})
	require.NoError(t, err)
	return body
}

func TestServerPlansOneBucketAndTwoNotifications(t *testing.T) {
	t.Parallel()
	input := notificationDeployment(t)
	server := pfEngine(t, groupOperations, nil)
	registry := groupRegistry{groupEnv: groupEnvBody, groupPack: groupPackBody}
	req := pfRequest(input)
	require.NoError(t, PrepareUnboundDeployment(req, server.URL, http.DefaultTransport, registry, false))
	require.Len(t, server.Requests(), 1)
	require.Equal(t, input, server.Requests()[0].Body, "the engine sees the original deployment before grouping")
	data, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), req.ContentLength)
	var result struct {
		Properties struct {
			Template struct {
				Resources map[string]struct {
					DependsOn  []string
					Properties struct{ Properties map[string]any }
				}
				Outputs json.RawMessage
			}
		}
	}
	require.NoError(t, json.Unmarshal(data, &result))
	entries := result.Properties.Template.Resources
	require.Len(t, entries, 4)
	members := entries["images"].Properties.Properties["__radiusDelegatingResources"].(string)
	require.Contains(t, members, "ObjectCreated")
	require.Contains(t, members, "ObjectRemoved")
	require.NotContains(t, members, "audit")
	for _, name := range []string{"created", "removed"} {
		require.Equal(t, []string{"images"}, entries[name].DependsOn)
		require.Equal(t, map[string]any{"__radiusDelegationRevision": "[reference('images').properties.status.delegationRevision]"}, entries[name].Properties.Properties)
	}
	require.Equal(t, "independent", entries["audit"].Properties.Properties["mode"])
	require.Len(t, entries["audit"].Properties.Properties["buckets"], 2, "ordinary recipes can still target multiple resources")
	require.Contains(t, string(result.Properties.Template.Outputs), "[reference('created').id]")

	ordinary := pfRequest(input)
	registry[groupPack] = `{"properties":{"recipes":{"Test.Storage/buckets":{"kind":"terraform","source":"ordinary"}}}}`
	require.NoError(t, PrepareUnboundDeployment(ordinary, server.URL, http.DefaultTransport, registry, false))
	unchanged, err := io.ReadAll(ordinary.Body)
	require.NoError(t, err)
	require.Equal(t, input, unchanged)
	require.Len(t, server.Requests(), 1, "ordinary deployments do not require engine preflight")
}

func TestDelegationPreflightsInnerModuleWithoutChangingItsAPI(t *testing.T) {
	t.Parallel()
	input := strings.Replace(string(notificationDeployment(t)), `"mode":"Incremental"`, `"expressionEvaluationOptions":{"scope":"inner"},"mode":"Incremental"`, 1)
	req := pfRequest([]byte(input))
	req.URL.RawQuery = "api-version=2025-04-01"
	server := pfEngine(t, groupOperations, nil)
	err := PrepareUnboundDeployment(req, server.URL, http.DefaultTransport, groupRegistry{groupEnv: groupEnvBody, groupPack: groupPackBody}, false)
	require.NoError(t, err)
	require.Len(t, server.Requests(), 1)
	require.Equal(t, preflightAPIVersion, server.Requests()[0].Query)
	require.NotContains(t, string(server.Requests()[0].Body), "expressionEvaluationOptions")
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, "api-version=2025-04-01", req.URL.RawQuery)
	require.Contains(t, string(body), `"expressionEvaluationOptions":{"scope":"inner"}`)
	require.Contains(t, string(body), "__radiusDelegatingResources")
}

func TestStaticExistingAndDisabledResourcesNeedNoRegistration(t *testing.T) {
	t.Parallel()
	input := []byte(`{"properties":{"mode":"Incremental","template":{
		"imports":{"radius":{"provider":"Radius"}},"resources":{
			"app":{"import":"radius","type":"Radius.Core/applications@2025-08-01-preview"},
			"existing":{"import":"radius","type":"Test.Storage/buckets@2025-08-01-preview","existing":true},
			"disabled":{"import":"radius","type":"Test.Storage/notifications@2025-08-01-preview","condition":false,
				"properties":{"properties":{"environment":"` + groupEnv + `"}}}
		}}}}`)
	server := pfEngine(t, groupOperations, nil)
	req := pfRequest(input)
	require.NoError(t, PrepareUnboundDeployment(req, server.URL, http.DefaultTransport, groupRegistry{}, false))
	require.Empty(t, server.Requests())
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, input, body)
}

func TestDelegationPlanUsesEvaluatedScopeAndDeclarations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, from, to, problem string }{
		{"wrong application", groupApp, groupApp + "-other", "same tenant"},
		{"denied owner", bucketID, strings.Replace(bucketID, "/dev/", "/other/", 1), "same resource group"},
		{"not typed", `"bucket"`, `"comment"`, "one distinct target"},
		{"conflicting typed leaves", `"bucket":"` + bucketID + `"`, `"buckets":["` + bucketID + `","` + bucketID + `-other"]`, `"created" reference[1]`},
		{"masked selector", `"embedded"`, `{"$secure":true}`, "must be a string"},
		{"masked environment", `"` + groupEnv + `"`, `{"$secure":true}`, "environment"},
		{"private transport", `"event"`, `"__radiusDelegatingResources"`, "reserved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := groupOperations()
			ops[1] = ops[1].WithBody(strings.Replace(string(ops[1].Body.Content), tc.from, tc.to, 1))
			server := pfEngine(t, func() []pt.Operation { return ops }, nil)
			req := pfRequest(notificationDeployment(t))
			err := PrepareUnboundDeployment(req, server.URL, http.DefaultTransport, groupRegistry{groupEnv: groupEnvBody, groupPack: groupPackBody}, false)
			require.ErrorContains(t, err, tc.problem)
			var invalid *invalidRequestError
			require.ErrorAs(t, err, &invalid)
			unmodified, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, notificationDeployment(t), unmodified)
		})
	}
	ops := append(groupOperations(), pt.Op(preflight.KindWrite, groupEnv).WithBody(groupEnvBody), pt.Op(preflight.KindWrite, groupPack).WithBody(groupPackBody))
	result := pt.Respond(pfDeployment, notificationDeployment(t), ops)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	expanded, err := preflight.DecodeResult(raw)
	require.NoError(t, err)
	plan, err := delegation.NewResolver(groupRegistry{}).Resolve(t.Context(), expanded.Deployment)
	require.NoError(t, err)
	require.Equal(t, []delegation.Group{{Owner: bucketID, Members: []string{createID, removeID}}}, plan.Groups)
}

func TestUnboundPlannerRefusesUnverifiableWork(t *testing.T) {
	t.Parallel()
	input := notificationDeployment(t)
	registry := groupRegistry{groupEnv: groupEnvBody, groupPack: groupPackBody}
	for _, name := range []string{"bound", "user policy", "changed digest", "different scope", "split consent"} {
		t.Run(name, func(t *testing.T) {
			server := pfEngine(t, groupOperations, func(result *pt.Result) {
				switch name {
				case "changed digest":
					result.InputDigest = "sha256:" + strings.Repeat("0", 64)
				case "different scope":
					result.Deployment.Scope += "-other"
					result.Seal()
				}
			})
			req := pfRequest(input)
			r := registry
			switch name {
			case "bound":
				req = req.WithContext(WithRoutedOperation(req.Context(), &model.Operation{}))
			case "split consent":
				r = groupRegistry{
					groupEnv:  `{"properties":{"recipePacks":["storage","notifications"]}}`,
					groupPack: `{"properties":{"recipes":{"Test.Storage/buckets":{"kind":"bicep","acceptsDelegationFrom":["Test.Storage/notifications"]}}}}`,
					pfScope + "/providers/Radius.Core/recipePacks/notifications": `{"properties":{"recipes":{"Test.Storage/notifications":{"kind":"terraform","delegateWhen":{"property":"mode","equals":"embedded","delegatesTo":"Test.Storage/buckets"}}}}}`,
				}
			}
			err := PrepareUnboundDeployment(req, server.URL, http.DefaultTransport, r, name == "user policy")
			if name == "split consent" {
				require.ErrorContains(t, err, "same recipe pack")
			} else {
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			}
			body, readErr := io.ReadAll(req.Body)
			require.NoError(t, readErr)
			require.Equal(t, input, body)
		})
	}
}

func TestGroupPreflightChecksOwnerAndEveryLogicalWriteWithoutGrantingALease(t *testing.T) {
	t.Parallel()
	for _, denied := range []string{"", bucketID, createID, removeID} {
		t.Run("deny "+denied, func(t *testing.T) {
			f, authority := newAuthorityFixture(t)
			catalog, err := authorization.NewCatalog([]authorization.Registration{{Type: "Test.Storage/buckets"}, {Type: "Test.Storage/notifications"}})
			require.NoError(t, err)
			authority.options.Catalog = catalog
			f.deniedTarget = denied
			// The submitted template updates only the members. The owner is
			// an existing read, not a proxy for the user's write permission.
			server := pfEngine(t, func() []pt.Operation {
				return append([]pt.Operation{pt.Op(preflight.KindRead, bucketID)}, groupOperations()[1:3]...)
			}, nil)
			authority.options.Work = pfResolver(t, server, *f.now).WithDelegationRegistry(groupRegistry{groupEnv: groupEnvBody, groupPack: groupPackBody})
			record, err := authority.Issue(t.Context(), pfRequest(notificationDeployment(t)))
			require.Nil(t, record)
			if denied == "" {
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			} else {
				requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
			}
			require.ElementsMatch(t, []authorization.Check{
				{Permission: "Test.Storage/buckets/write", Target: strings.ToLower(bucketID)},
				{Permission: "Test.Storage/notifications/write", Target: strings.ToLower(createID)},
				{Permission: "Test.Storage/notifications/write", Target: strings.ToLower(removeID)},
			}, f.policyChecks)
			page, err := f.store.db.Query(t.Context(), database.Query{RootScope: model.RootScope, ResourceType: model.RecordType})
			require.NoError(t, err)
			require.Empty(t, page.Items)
		})
	}
}
