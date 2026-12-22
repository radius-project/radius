// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dependency

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	model "github.com/radius-project/radius/pkg/authz/execution"
	corev20231001 "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	corev20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	daprv20231001 "github.com/radius-project/radius/pkg/daprrp/api/v20231001preview"
	dsv20231001 "github.com/radius-project/radius/pkg/datastoresrp/api/v20231001preview"
	msgv20231001 "github.com/radius-project/radius/pkg/messagingrp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

var _ execution.DependencyResolver = (*Resolver)(nil)

const (
	v2023 = "2023-10-01-preview"
	v2025 = "2025-08-01-preview"
	rg    = "/planes/radius/local/resourceGroups/rg/providers/"
	other = "/planes/radius/local/resourceGroups/other/providers/"

	app        = rg + "Applications.Core/applications/app"
	env        = rg + "Applications.Core/environments/env"
	coreEnv    = rg + "Radius.Core/environments/env"
	coreApp    = rg + "Radius.Core/applications/app"
	store      = rg + "Applications.Core/secretStores/store"
	volume     = rg + "Applications.Core/volumes/data"
	redis      = other + "Applications.Datastores/redisCaches/cache"
	postgres   = rg + "Radius.Data/postgreSqlDatabases/db"
	secret     = rg + "Radius.Security/secrets/creds"
	pack       = rg + "Radius.Core/recipePacks/pack"
	bicepSet   = rg + "Radius.Core/bicepSettings/bicep"
	tfSet      = rg + "Radius.Core/terraformSettings/tf"
	azureVault = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/kv"
	awsBucket  = "/planes/aws/aws/accounts/123/regions/us-east-1/providers/AWS.S3/Bucket/b"
	worker     = "applications-rp.radius-system.svc"
)

// bind returns an operation whose approval UCP bound to exactly this input.
func bind(t *testing.T, method, path, apiVersion, body string) (model.Operation, model.Input) {
	t.Helper()
	input := model.Input{Method: method, Path: path, APIVersion: apiVersion}
	if body != "" {
		input.Body = []byte(body)
	}
	resourceType := "unknown/type"
	if id, err := resources.ParseResource(path); err == nil && id.IsResource() {
		resourceType = strings.ToLower(id.Type())
	}
	action := resourceType + "/write"
	if method == http.MethodDelete {
		action = resourceType + "/delete"
	}
	approval, err := model.BindInput(strings.ToLower(path), action, worker, input)
	require.NoError(t, err)
	return model.Operation{ID: "00000000-0000-4000-8000-000000000001", Approval: approval}, input
}

func resolve(t *testing.T, method, path, apiVersion, body string) ([]string, error) {
	t.Helper()
	op, input := bind(t, method, path, apiVersion, body)
	return NewResolver().Dependencies(t.Context(), op, input)
}

func TestDependencies_Supported(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		path       string
		apiVersion string
		body       string
		want       []string
	}{
		{
			name:       "Applications.Core applications declare their environment",
			path:       rg + "Applications.Core/applications/app",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `","extensions":[{"kind":"kubernetesNamespace","namespace":"ns"}]}}`,
			want:       []string{env},
		},
		{
			name:       "Applications.Core applications accept a Radius.Core environment",
			path:       rg + "Applications.Core/applications/app",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + coreEnv + `"}}`,
			want:       []string{coreEnv},
		},
		{
			name:       "containers declare application, environment, connections, secret and volume sources",
			path:       rg + "Applications.Core/containers/frontend",
			apiVersion: v2023,
			body: `{"properties":{` +
				`"application":"` + app + `","environment":"` + env + `",` +
				`"connections":{` +
				`"cache":{"source":"` + redis + `"},` +
				`"db":{"source":"` + postgres + `","disableDefaultEnvVars":true},` +
				`"web":{"source":"http://backend:8080"},` +
				`"vault":{"source":"` + azureVault + `","iam":{"kind":"azure","roles":["reader"]}},` +
				`"bucket":{"source":"` + awsBucket + `"}},` +
				`"container":{"image":"nginx",` +
				`"env":{"PLAIN":{"value":"x"},"K8S":{"valueFrom":{"secretRef":{"source":"k8s-secret","key":"k"}}},` +
				`"RADIUS":{"valueFrom":{"secretRef":{"source":"` + store + `","key":"k"}}}},` +
				`"volumes":{"data":{"kind":"persistent","source":"` + volume + `","mountPath":"/data"},` +
				`"tmp":{"kind":"ephemeral","managedStore":"memory","mountPath":"/tmp"}}},` +
				`"extensions":[{"kind":"daprSidecar","appId":"a"},{"kind":"manualScaling","replicas":2},` +
				`{"kind":"kubernetesMetadata","labels":{"a":"b"}}],` +
				`"resources":[{"id":"` + rg + `Applications.Core/secretStores/ignored"}]}}`,
			want: []string{app, env, redis, postgres, store, volume},
		},
		{
			name:       "containers without optional references declare only their application",
			path:       rg + "Applications.Core/containers/frontend",
			apiVersion: v2023,
			body:       `{"properties":{"application":"` + app + `","container":{"image":"nginx"}}}`,
			want:       []string{app},
		},
		{
			name:       "connections do not infer a Radius plane from a nested scope",
			path:       rg + "Applications.Core/containers/frontend",
			apiVersion: v2023,
			body: `{"properties":{"application":"` + app + `","container":{"image":"nginx"},` +
				`"connections":{"radius":{"source":"` + redis + `"},` +
				`"foreign":{"source":"/planes/aws/aws/radius/local/resourceGroups/rg/providers/Applications.Datastores/redisCaches/cache"},` +
				`"unqualified":{"source":"/radius/local/resourceGroups/rg/providers/Applications.Datastores/redisCaches/cache"}}}}`,
			want: []string{app, redis},
		},
		{
			name:       "gateways declare application, environment and TLS certificate store",
			path:       rg + "Applications.Core/gateways/gw",
			apiVersion: v2023,
			body: `{"properties":{"application":"` + app + `","environment":"` + env + `",` +
				`"routes":[{"path":"/","destination":"http://frontend:80"}],"tls":{"certificateFrom":"` + store + `"}}}`,
			want: []string{app, env, store},
		},
		{
			name:       "gateways without TLS or environment declare only their application",
			path:       rg + "Applications.Core/gateways/gw",
			apiVersion: v2023,
			body:       `{"properties":{"application":"` + app + `","routes":[{"path":"/","destination":"http://frontend:80"}]}}`,
			want:       []string{app},
		},
		{
			name:       "Key Vault volumes declare Radius references only",
			path:       rg + "Applications.Core/volumes/kv",
			apiVersion: v2023,
			body:       `{"properties":{"kind":"azure.com.keyvault","application":"` + app + `","resource":"` + azureVault + `"}}`,
			want:       []string{app},
		},
		{
			name:       "secret stores declare application and environment, not the external store",
			path:       rg + "Applications.Core/secretStores/s",
			apiVersion: v2023,
			body: `{"properties":{"application":"` + app + `","environment":"` + env + `",` +
				`"resource":"ns/name","data":{"k":{"value":"v"}}}}`,
			want: []string{app, env},
		},
		{
			name:       "secret stores without references are positively empty",
			path:       rg + "Applications.Core/secretStores/s",
			apiVersion: v2023,
			body:       `{"properties":{"data":{"k":{"value":"v"}}}}`,
			want:       []string{},
		},
		{
			name:       "extenders declare environment and application, not additional properties",
			path:       rg + "Applications.Core/extenders/e",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `","application":"` + app + `","other":"` + store + `"}}`,
			want:       []string{env, app},
		},
		{
			name:       "Dapr state stores declare environment and application",
			path:       rg + "Applications.Dapr/stateStores/s",
			apiVersion: v2023,
			body: `{"properties":{"environment":"` + env + `","application":"` + app + `",` +
				`"resourceProvisioning":"manual","type":"state.redis","version":"v1",` +
				`"resources":[{"id":"` + azureVault + `"}],"metadata":{"k":{"secretKeyRef":{"name":"n","key":"k"}}}}}`,
			want: []string{env, app},
		},
		{
			name:       "Dapr pub/sub brokers declare their environment",
			path:       rg + "Applications.Dapr/pubSubBrokers/p",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `"}}`,
			want:       []string{env},
		},
		{
			name:       "Dapr secret stores declare their environment",
			path:       rg + "Applications.Dapr/secretStores/s",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `"}}`,
			want:       []string{env},
		},
		{
			name:       "Dapr configuration stores declare their environment",
			path:       rg + "Applications.Dapr/configurationStores/c",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `"}}`,
			want:       []string{env},
		},
		{
			name:       "Mongo databases declare environment and application",
			path:       rg + "Applications.Datastores/mongoDatabases/m",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `","application":"` + app + `"}}`,
			want:       []string{env, app},
		},
		{
			name:       "Redis caches declare their environment",
			path:       rg + "Applications.Datastores/redisCaches/r",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + coreEnv + `"}}`,
			want:       []string{coreEnv},
		},
		{
			name:       "SQL databases declare their environment",
			path:       rg + "Applications.Datastores/sqlDatabases/s",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `"}}`,
			want:       []string{env},
		},
		{
			name:       "RabbitMQ queues declare environment and application",
			path:       rg + "Applications.Messaging/rabbitMQQueues/q",
			apiVersion: v2023,
			body:       `{"properties":{"environment":"` + env + `","application":"` + app + `"}}`,
			want:       []string{env, app},
		},
		{
			name:       "Radius.Core applications declare their environment",
			path:       rg + "Radius.Core/applications/app",
			apiVersion: v2025,
			body:       `{"properties":{"environment":"` + coreEnv + `"}}`,
			want:       []string{coreEnv},
		},
		{
			name:       "Radius.Core environments declare recipe packs and settings",
			path:       rg + "Radius.Core/environments/env",
			apiVersion: v2025,
			body: `{"properties":{"recipePacks":["` + pack + `"],"bicepSettings":"` + bicepSet + `",` +
				`"terraformSettings":"` + tfSet + `","providers":{"kubernetes":{"namespace":"ns"},` +
				`"azure":{"subscriptionId":"sub","resourceGroupName":"rg"}}}}`,
			want: []string{pack, bicepSet, tfSet},
		},
		{
			name:       "Radius.Core environments resolve bare recipe pack names in their own resource group",
			path:       rg + "Radius.Core/environments/env",
			apiVersion: v2025,
			body:       `{"properties":{"recipePacks":["pack","` + pack + `","other"]}}`,
			want:       []string{pack, rg + "Radius.Core/recipePacks/other"},
		},
		{
			name:       "Radius.Core environments without references are positively empty",
			path:       rg + "Radius.Core/environments/env",
			apiVersion: v2025,
			body:       `{"properties":{}}`,
			want:       []string{},
		},
		{
			name:       "recipe packs have no connections",
			path:       rg + "Radius.Core/recipePacks/pack",
			apiVersion: v2025,
			body:       `{"properties":{"recipes":{"Radius.Data/redisCaches":{"kind":"bicep","source":"ghcr.io/r/redis:1"}}}}`,
			want:       []string{},
		},
		{
			name:       "Bicep settings declare basic-auth secrets",
			path:       rg + "Radius.Core/bicepSettings/bicep",
			apiVersion: v2025,
			body: `{"properties":{"registryAuthentications":{` +
				`"ghcr.io":{"authenticationMethod":"BasicAuth","basicAuthSecretId":"` + secret + `"},` +
				`"acr.io":{"authenticationMethod":"AzureWorkloadIdentity","azureWiClientId":"c","azureWiTenantId":"t"}}}}`,
			want: []string{secret},
		},
		{
			name:       "Terraform settings declare credential secrets",
			path:       rg + "Radius.Core/terraformSettings/tf",
			apiVersion: v2025,
			body: `{"properties":{"terraformrc":{"credentials":{"app.terraform.io":{"secret":"` + secret + `"}},` +
				`"providerInstallation":{"direct":{"include":["*"]}}},"env":{"TF_LOG":"INFO"},` +
				`"backend":{"type":"s3","bucket":"b","region":"r"}}}`,
			want: []string{secret},
		},
		{
			name:       "Terraform settings without credentials are positively empty",
			path:       rg + "Radius.Core/terraformSettings/tf",
			apiVersion: v2025,
			body:       `{"properties":{"env":{"TF_LOG":"INFO"}}}`,
			want:       []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolve(t, http.MethodPut, tt.path, tt.apiVersion, tt.body)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.ElementsMatch(t, tt.want, got)
		})
	}
}

func TestDependencies_ResultIsExactSortedAndDeduplicated(t *testing.T) {
	t.Parallel()
	upper := strings.Replace(redis, "Applications.Datastores/redisCaches", "APPLICATIONS.DATASTORES/REDISCACHES", 1)
	body := `{"properties":{"application":"` + app + `","container":{"image":"i"},"connections":{` +
		`"a":{"source":"` + redis + `"},"b":{"source":"` + upper + `"},"c":{"source":"` + app + `"}}}}`
	got, err := resolve(t, http.MethodPut, rg+"Applications.Core/containers/frontend", v2023, body)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, redis, got[0], "first occurrence wins and results sort without regard to case")
	require.Equal(t, app, got[1])
}

func TestDependencies_Delete(t *testing.T) {
	t.Parallel()

	t.Run("delete without a body is positively empty", func(t *testing.T) {
		t.Parallel()
		got, err := resolve(t, http.MethodDelete, rg+"Applications.Core/containers/frontend", v2023, "")
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Empty(t, got)
	})

	t.Run("delete with a body is malformed", func(t *testing.T) {
		t.Parallel()
		got, err := resolve(t, http.MethodDelete, rg+"Applications.Core/containers/frontend", v2023, `{"properties":{}}`)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Nil(t, got)
	})

	t.Run("delete of an unsupported type is unsupported", func(t *testing.T) {
		t.Parallel()
		got, err := resolve(t, http.MethodDelete, rg+"Radius.Data/postgreSqlDatabases/db", v2025, "")
		require.ErrorIs(t, err, ErrUnsupported)
		require.Nil(t, got)
	})
}

func TestDependencies_Unsupported(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		method     string
		path       string
		apiVersion string
		body       string
	}{
		{"unknown API version", http.MethodPut, rg + "Applications.Core/containers/c", "2022-03-15-privatepreview", `{"properties":{}}`},
		{"API version from another namespace", http.MethodPut, rg + "Applications.Core/containers/c", v2025, `{"properties":{}}`},
		{"API version differing in case", http.MethodPut, rg + "Applications.Core/containers/c", "2023-10-01-PREVIEW", `{"properties":{}}`},
		{"Applications.Core environments", http.MethodPut, rg + "Applications.Core/environments/env", v2023, `{"properties":{}}`},
		{"dynamic resource type", http.MethodPut, rg + "Radius.Data/postgreSqlDatabases/db", v2025, `{"properties":{"environment":"` + coreEnv + `"}}`},
		{"unknown type in a built-in namespace", http.MethodPut, rg + "Applications.Core/widgets/w", v2023, `{"properties":{}}`},
		{"nested resource type", http.MethodPut, rg + "Applications.Core/containers/c/widgets/w", v2023, `{"properties":{}}`},
		{"deployment engine", http.MethodPut, rg + "Microsoft.Resources/deployments/d", "2020-10-01", `{"properties":{}}`},
		{"PATCH input is partial", http.MethodPatch, rg + "Applications.Core/containers/c", v2023, `{"properties":{}}`},
		{"POST action input", http.MethodPost, rg + "Applications.Core/containers/c", v2023, `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolve(t, tt.method, tt.path, tt.apiVersion, tt.body)
			require.ErrorIs(t, err, ErrUnsupported)
			require.Nil(t, got)
		})
	}
}

func TestDependencies_BindingMismatch(t *testing.T) {
	t.Parallel()
	path := rg + "Applications.Core/containers/frontend"
	body := `{"properties":{"application":"` + app + `","container":{"image":"i"}}}`

	tests := []struct {
		name   string
		mutate func(*model.Operation, *model.Input)
	}{
		{"body differs from the bound input", func(_ *model.Operation, in *model.Input) {
			in.Body = []byte(`{"properties":{"application":"` + app + `","connections":{"x":{"source":"` + redis + `"}}}}`)
		}},
		{"API version differs from the bound input", func(_ *model.Operation, in *model.Input) { in.APIVersion = v2025 }},
		{"recipe added to the bound input", func(_ *model.Operation, in *model.Input) { in.Recipe = &model.RecipeReference{} }},
		{"legacy stored hash", func(op *model.Operation, _ *model.Input) { op.Approval.InputHash = "sha256:abc" }},
		{"missing stored hash", func(op *model.Operation, _ *model.Input) { op.Approval.InputHash = "" }},
		{"noncanonical input", func(_ *model.Operation, in *model.Input) { in.Body = []byte(`{"a":1,"a":2}`) }},
		{"operation resource differs from the input path", func(op *model.Operation, _ *model.Input) {
			op.Approval.ResourceID = strings.ToLower(rg + "Applications.Core/containers/other")
		}},
		{"operation action differs from the method", func(op *model.Operation, _ *model.Input) {
			op.Approval.Action = "Applications.Core/containers/delete"
		}},
		{"operation action names another type", func(op *model.Operation, _ *model.Input) {
			op.Approval.Action = "Applications.Core/gateways/write"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			op, input := bind(t, http.MethodPut, path, v2023, body)
			tt.mutate(&op, &input)
			got, err := NewResolver().Dependencies(t.Context(), op, input)
			require.ErrorIs(t, err, ErrInputMismatch)
			require.Nil(t, got)
		})
	}

	t.Run("operation resource and action match without regard to case", func(t *testing.T) {
		t.Parallel()
		op, input := bind(t, http.MethodPut, path, v2023, body)
		op.Approval.ResourceID = strings.ToUpper(op.Approval.ResourceID)
		op.Approval.Action = strings.ToUpper(op.Approval.Action)
		got, err := NewResolver().Dependencies(t.Context(), op, input)
		require.NoError(t, err)
		require.Equal(t, []string{app}, got)
	})

	t.Run("noncanonical input path", func(t *testing.T) {
		t.Parallel()
		for _, p := range []string{
			rg + "Applications.Core/containers",
			"/planes/radius/local/resourceGroups/rg/Providers/Applications.Core/containers/frontend",
			"/planes/radius/local/resourceGroups/rg",
		} {
			op, input := bind(t, http.MethodPut, p, v2023, body)
			got, err := NewResolver().Dependencies(t.Context(), op, input)
			require.ErrorIs(t, err, ErrInvalidInput, p)
			require.Nil(t, got)
		}
	})
}

func TestDependencies_BindingUsesCanonicalKeys(t *testing.T) {
	t.Parallel()
	path := rg + "Applications.Core/containers/samplekey"
	body := `{"properties":{"application":"` + app + `","container":{"image":"i"}}}`
	for _, tc := range []struct {
		name     string
		resource string
		action   string
		denied   bool
	}{
		{name: "ASCII case", resource: strings.ToUpper(path), action: "APPLICATIONS.CORE/CONTAINERS/WRITE"},
		{name: "Kelvin storage equivalent", resource: strings.Replace(path, "key", "\u212aey", 1), action: "Applications.Core/containers/write"},
		{name: "long s distinct resource", resource: strings.Replace(path, "sample", "\u017fample", 1), action: "Applications.Core/containers/write", denied: true},
		{name: "long s distinct action", resource: path, action: "Applications.Core/container\u017f/write", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			op, input := bind(t, http.MethodPut, path, v2023, body)
			op.Approval.ResourceID, op.Approval.Action = tc.resource, tc.action
			got, err := NewResolver().Dependencies(t.Context(), op, input)
			if tc.denied {
				require.ErrorIs(t, err, ErrInputMismatch)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{app}, got)
		})
	}
}

func TestDependencies_Malformed(t *testing.T) {
	t.Parallel()
	container := rg + "Applications.Core/containers/frontend"
	gateway := rg + "Applications.Core/gateways/gw"
	withApp := func(rest string) string {
		return `{"properties":{"application":"` + app + `"` + rest + `}}`
	}
	withImage := func(rest string) string {
		return withApp(`,"container":{"image":"i"}` + rest)
	}

	tests := []struct {
		name       string
		path       string
		apiVersion string
		body       string
	}{
		{"absent body", container, v2023, ""},
		{"null body", container, v2023, `null`},
		{"array body", container, v2023, `[]`},
		{"missing properties", container, v2023, `{"name":"frontend"}`},
		{"null properties", container, v2023, `{"properties":null}`},
		{"properties of the wrong JSON type", container, v2023, `{"properties":"x"}`},
		{"missing required application", container, v2023, `{"properties":{"container":{"image":"nginx"}}}`},
		{"missing container", container, v2023, withApp("")},
		{"empty application", container, v2023, `{"properties":{"application":""}}`},
		{"application of the wrong JSON type", container, v2023, `{"properties":{"application":1}}`},
		{"application of the wrong resource type", container, v2023, `{"properties":{"application":"` + env + `"}}`},
		{"application in another plane", container, v2023, `{"properties":{"application":"/planes/aws/aws/accounts/1/regions/r/providers/Applications.Core/applications/app"}}`},
		{"application with a nested Radius scope in another plane", container, v2023, `{"properties":{"application":"/planes/aws/aws/radius/local/resourceGroups/rg/providers/Applications.Core/applications/app","container":{"image":"nginx"}}}`},
		{"unqualified application with a Radius scope", container, v2023, `{"properties":{"application":"/radius/local/resourceGroups/rg/providers/Applications.Core/applications/app","container":{"image":"nginx"}}}`},
		{"environment with a nested Radius scope in another plane", container, v2023, withImage(`,"environment":"/planes/aws/aws/radius/local/resourceGroups/rg/providers/Applications.Core/environments/env"`)},
		{"unqualified environment with a Radius scope", container, v2023, withImage(`,"environment":"/radius/local/resourceGroups/rg/providers/Applications.Core/environments/env"`)},
		{"environment of the wrong resource type", container, v2023, withApp(`,"environment":"` + app + `"`)},
		{"application with trailing slash", container, v2023, `{"properties":{"application":"` + app + `/"}}`},
		{"application with noncanonical planes segment", container, v2023, `{"properties":{"application":"/Planes/radius/local/resourceGroups/rg/providers/Applications.Core/applications/app"}}`},
		{"application scope", container, v2023, `{"properties":{"application":"/planes/radius/local/resourceGroups/rg"}}`},
		{"application collection", container, v2023, `{"properties":{"application":"` + rg + `Applications.Core/applications"}}`},
		{"application with double slash", container, v2023, `{"properties":{"application":"//planes/radius/local/resourceGroups/rg/providers/Applications.Core/applications/app"}}`},
		{"application with a query", container, v2023, `{"properties":{"application":"` + app + `?api-version=1"}}`},
		{"application with non-ASCII", container, v2023, `{"properties":{"application":"` + rg + `Applications.Core/applications/\u212aapp"}}`},
		{"application with whitespace", container, v2023, `{"properties":{"application":" ` + app + `"}}`},
		{"application with an escape", container, v2023, `{"properties":{"application":"` + rg + `Applications.Core/applications/a%2Fb"}}`},
		{"relative application", container, v2023, `{"properties":{"application":"app"}}`},
		{"null connection", container, v2023, withImage(`,"connections":{"x":null}`)},
		{"connection without source", container, v2023, withImage(`,"connections":{"x":{}}`)},
		{"connection with empty source", container, v2023, withImage(`,"connections":{"x":{"source":""}}`)},
		{"connection source that is neither ID nor URL", container, v2023, withImage(`,"connections":{"x":{"source":"backend"}}`)},
		{"connection source with a malformed ID", container, v2023, withImage(`,"connections":{"x":{"source":"/planes/radius/local/resourceGroups/rg/providers"}}`)},
		{"connection source scope", container, v2023, withImage(`,"connections":{"x":{"source":"/planes/radius/local/resourceGroups/rg"}}`)},
		{"connection source collection", container, v2023, withImage(`,"connections":{"x":{"source":"` + rg + `Applications.Datastores/redisCaches"}}`)},
		{"connections of the wrong JSON type", container, v2023, withImage(`,"connections":[]`)},
		{"null environment variable", container, v2023, withApp(`,"container":{"image":"i","env":{"X":null}}`)},
		{"secret reference without source", container, v2023, withApp(`,"container":{"image":"i","env":{"X":{"valueFrom":{"secretRef":{"key":"k"}}}}}`)},
		{"secret reference to another type", container, v2023, withApp(`,"container":{"image":"i","env":{"X":{"valueFrom":{"secretRef":{"source":"` + volume + `","key":"k"}}}}}`)},
		{"secret reference with malformed ID", container, v2023, withApp(`,"container":{"image":"i","env":{"X":{"valueFrom":{"secretRef":{"source":"/x","key":"k"}}}}}`)},
		{"value from without a secret reference", container, v2023, withApp(`,"container":{"image":"i","env":{"X":{"valueFrom":{}}}}`)},
		{"null volume", container, v2023, withApp(`,"container":{"image":"i","volumes":{"v":null}}`)},
		{"unknown volume kind", container, v2023, withApp(`,"container":{"image":"i","volumes":{"v":{"kind":"hostPath","source":"` + volume + `"}}}`)},
		{"volume without kind", container, v2023, withApp(`,"container":{"image":"i","volumes":{"v":{"source":"` + volume + `"}}}`)},
		{"persistent volume without source", container, v2023, withApp(`,"container":{"image":"i","volumes":{"v":{"kind":"persistent","mountPath":"/d"}}}`)},
		{"persistent volume of the wrong type", container, v2023, withApp(`,"container":{"image":"i","volumes":{"v":{"kind":"persistent","source":"` + store + `"}}}`)},
		{"unknown extension kind", container, v2023, withImage(`,"extensions":[{"kind":"sidecar","source":"` + store + `"}]`)},
		{"null extension", container, v2023, withImage(`,"extensions":[null]`)},
		{"gateway TLS store of the wrong type", gateway, v2023, withApp(`,"tls":{"certificateFrom":"` + volume + `"}`)},
		{"gateway TLS store that is not an ID", gateway, v2023, withApp(`,"tls":{"certificateFrom":"name"}`)},
		{"gateway without application", gateway, v2023, `{"properties":{}}`},
		{"gateway environment of the wrong type", gateway, v2023, withApp(`,"environment":"` + store + `"`)},
		{"secret store application of the wrong type", rg + "Applications.Core/secretStores/s", v2023, `{"properties":{"application":"` + env + `"}}`},
		{"secret store environment of the wrong type", rg + "Applications.Core/secretStores/s", v2023, `{"properties":{"environment":"` + app + `"}}`},
		{"volume environment of the wrong type", rg + "Applications.Core/volumes/v", v2023, `{"properties":{"kind":"azure.com.keyvault","application":"` + app + `","environment":"` + app + `"}}`},
		{"Bicep settings of the wrong type", rg + "Radius.Core/environments/env", v2025, `{"properties":{"bicepSettings":"` + tfSet + `"}}`},
		{"volume of unknown kind", rg + "Applications.Core/volumes/v", v2023, `{"properties":{"kind":"nfs","application":"` + app + `"}}`},
		{"volume without application", rg + "Applications.Core/volumes/v", v2023, `{"properties":{"kind":"azure.com.keyvault"}}`},
		{"application without environment", rg + "Applications.Core/applications/a", v2023, `{"properties":{}}`},
		{"application with unknown extension kind", rg + "Applications.Core/applications/a", v2023, `{"properties":{"environment":"` + env + `","extensions":[{"kind":"other"}]}}`},
		{"portable resource without environment", rg + "Applications.Datastores/redisCaches/r", v2023, `{"properties":{"application":"` + app + `"}}`},
		{"extender without environment", rg + "Applications.Core/extenders/e", v2023, `{"properties":{}}`},
		{"Dapr resource with application of the wrong type", rg + "Applications.Dapr/stateStores/s", v2023, `{"properties":{"environment":"` + env + `","application":"` + coreApp + `"}}`},
		{"recipe pack that is neither a name nor an ID", rg + "Radius.Core/environments/env", v2025, `{"properties":{"recipePacks":["team/pack"]}}`},
		{"recipe pack name with a reserved character", rg + "Radius.Core/environments/env", v2025, `{"properties":{"recipePacks":["pack?x"]}}`},
		{"empty recipe pack name", rg + "Radius.Core/environments/env", v2025, `{"properties":{"recipePacks":[""]}}`},
		{"null recipe pack", rg + "Radius.Core/environments/env", v2025, `{"properties":{"recipePacks":[null]}}`},
		{"recipe pack of the wrong type", rg + "Radius.Core/environments/env", v2025, `{"properties":{"recipePacks":["` + bicepSet + `"]}}`},
		{"Terraform settings of the wrong type", rg + "Radius.Core/environments/env", v2025, `{"properties":{"terraformSettings":"` + bicepSet + `"}}`},
		{"Radius.Core application without environment", rg + "Radius.Core/applications/app", v2025, `{"properties":{}}`},
		{"null registry authentication", rg + "Radius.Core/bicepSettings/b", v2025, `{"properties":{"registryAuthentications":{"r":null}}}`},
		{"basic-auth secret of the wrong type", rg + "Radius.Core/bicepSettings/b", v2025, `{"properties":{"registryAuthentications":{"r":{"basicAuthSecretId":"` + store + `"}}}}`},
		{"null Terraform credential", rg + "Radius.Core/terraformSettings/t", v2025, `{"properties":{"terraformrc":{"credentials":{"h":null}}}}`},
		{"Terraform credential secret that is not an ID", rg + "Radius.Core/terraformSettings/t", v2025, `{"properties":{"terraformrc":{"credentials":{"h":{"secret":"name"}}}}}`},
		{"null recipe definition", rg + "Radius.Core/recipePacks/p", v2025, `{"properties":{"recipes":{"T":null}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			op, input := bind(t, http.MethodPut, tt.path, tt.apiVersion, tt.body)
			got, err := NewResolver().Dependencies(t.Context(), op, input)
			require.ErrorIs(t, err, ErrInvalidInput)
			require.Nil(t, got)
		})
	}
}

// TestDependencies_EveryTypeRequiresWellFormedProperties checks each
// supported type rejects absent, null and mistyped properties.
func TestDependencies_EveryTypeRequiresWellFormedProperties(t *testing.T) {
	t.Parallel()
	for _, s := range Supported() {
		for _, body := range []string{`{}`, `{"properties":null}`, `{"properties":1}`} {
			t.Run(s.ResourceType+" "+body, func(t *testing.T) {
				t.Parallel()
				got, err := resolve(t, http.MethodPut, rg+s.ResourceType+"/name", s.APIVersion, body)
				require.ErrorIs(t, err, ErrInvalidInput)
				require.Nil(t, got)
			})
		}
	}
}

func TestDependencies_Lifecycle(t *testing.T) {
	t.Parallel()
	op, input := bind(t, http.MethodPut, rg+"Radius.Core/recipePacks/pack", v2025, `{"properties":{}}`)

	t.Run("canceled context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		got, err := NewResolver().Dependencies(ctx, op, input)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, got)
	})

	t.Run("uninitialized resolver", func(t *testing.T) {
		t.Parallel()
		for _, r := range []*Resolver{nil, {}} {
			got, err := r.Dependencies(t.Context(), op, input)
			require.ErrorIs(t, err, ErrUnsupported)
			require.Nil(t, got)
		}
	})
}

func TestInspectDeclarations(t *testing.T) {
	t.Parallel()
	for _, path := range []string{app, coreApp, rg + "Applications.Core/containers/frontend"} {
		t.Run(path, func(t *testing.T) {
			apiVersion := v2023
			body := `{"properties":{"environment":"` + env + `"}}`
			wantApp := path
			if path == coreApp {
				apiVersion = v2025
			}
			if strings.Contains(path, "/containers/") {
				body = `{"properties":{"application":"` + app + `","container":{"image":"i"}}}`
				wantApp = app
			}
			op, input := bind(t, http.MethodPut, path, apiVersion, body)
			r := NewResolver()
			declarations, err := r.Inspect(t.Context(), input)
			require.NoError(t, err)
			require.Equal(t, wantApp, declarations.Application)
			dependencies, err := r.Dependencies(t.Context(), op, input)
			require.NoError(t, err)
			require.Equal(t, dependencies, declarations.Dependencies)
			if path == app || path == coreApp {
				require.Equal(t, env, declarations.Environment)
			} else {
				require.Empty(t, declarations.Environment, "declaration extraction must not infer live state")
			}
			input.Body = []byte(`{"properties":{},"properties":{}}`)
			declarations, err = r.Inspect(t.Context(), input)
			require.Error(t, err)
			require.Equal(t, Declarations{}, declarations)
		})
	}
}

func TestSupported(t *testing.T) {
	t.Parallel()
	want := []Support{
		{"Applications.Core/applications", v2023},
		{"Applications.Core/containers", v2023},
		{"Applications.Core/extenders", v2023},
		{"Applications.Core/gateways", v2023},
		{"Applications.Core/secretStores", v2023},
		{"Applications.Core/volumes", v2023},
		{"Applications.Dapr/configurationStores", v2023},
		{"Applications.Dapr/pubSubBrokers", v2023},
		{"Applications.Dapr/secretStores", v2023},
		{"Applications.Dapr/stateStores", v2023},
		{"Applications.Datastores/mongoDatabases", v2023},
		{"Applications.Datastores/redisCaches", v2023},
		{"Applications.Datastores/sqlDatabases", v2023},
		{"Applications.Messaging/rabbitMQQueues", v2023},
		{"Radius.Core/applications", v2025},
		{"Radius.Core/bicepSettings", v2025},
		{"Radius.Core/environments", v2025},
		{"Radius.Core/recipePacks", v2025},
		{"Radius.Core/terraformSettings", v2025},
	}
	require.Equal(t, want, Supported())
}

// TestModelFieldsReviewed fails when a regenerated API model gains or loses a
// field. A new field may carry a reference, so each extractor and this list
// must be reviewed together.
func TestModelFieldsReviewed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		model  any
		fields []string
	}{
		{corev20231001.ApplicationProperties{}, []string{"Environment", "Extensions", "ProvisioningState", "Status"}},
		{corev20231001.ContainerProperties{}, []string{"Application", "Connections", "Container", "Environment", "Extensions", "Identity", "ProvisioningState", "ResourceProvisioning", "Resources", "RestartPolicy", "Runtimes", "Status"}},
		{corev20231001.ConnectionProperties{}, []string{"DisableDefaultEnvVars", "Iam", "Source"}},
		{corev20231001.Container{}, []string{"Args", "Command", "Env", "Image", "ImagePullPolicy", "LivenessProbe", "Ports", "ReadinessProbe", "Volumes", "WorkingDir"}},
		{corev20231001.EnvironmentVariable{}, []string{"Value", "ValueFrom"}},
		{corev20231001.EnvironmentVariableReference{}, []string{"SecretRef"}},
		{corev20231001.SecretReference{}, []string{"Key", "Source"}},
		{corev20231001.PersistentVolume{}, []string{"Kind", "MountPath", "Permission", "Source"}},
		{corev20231001.EphemeralVolume{}, []string{"Kind", "ManagedStore", "MountPath"}},
		{corev20231001.GatewayProperties{}, []string{"Application", "Environment", "Hostname", "Internal", "ProvisioningState", "Routes", "Status", "TLS", "URL"}},
		{corev20231001.GatewayTLS{}, []string{"CertificateFrom", "MinimumProtocolVersion", "SSLPassthrough"}},
		{corev20231001.AzureKeyVaultVolumeProperties{}, []string{"Application", "Certificates", "Environment", "Keys", "Kind", "ProvisioningState", "Resource", "Secrets", "Status"}},
		{corev20231001.SecretStoreProperties{}, []string{"Application", "Data", "Environment", "ProvisioningState", "Resource", "Status", "Type"}},
		{corev20231001.ExtenderProperties{}, []string{"AdditionalProperties", "Application", "Environment", "ProvisioningState", "Recipe", "ResourceProvisioning", "Secrets", "Status"}},
		{daprv20231001.DaprConfigurationStoreProperties{}, []string{"Application", "Auth", "ComponentName", "Environment", "Metadata", "ProvisioningState", "Recipe", "ResourceProvisioning", "Resources", "Status", "Type", "Version"}},
		{daprv20231001.DaprPubSubBrokerProperties{}, []string{"Application", "Auth", "ComponentName", "Environment", "Metadata", "ProvisioningState", "Recipe", "ResourceProvisioning", "Resources", "Status", "Type", "Version"}},
		{daprv20231001.DaprSecretStoreProperties{}, []string{"Application", "ComponentName", "Environment", "Metadata", "ProvisioningState", "Recipe", "ResourceProvisioning", "Status", "Type", "Version"}},
		{daprv20231001.DaprStateStoreProperties{}, []string{"Application", "Auth", "ComponentName", "Environment", "Metadata", "ProvisioningState", "Recipe", "ResourceProvisioning", "Resources", "Status", "Type", "Version"}},
		{dsv20231001.MongoDatabaseProperties{}, []string{"Application", "Database", "Environment", "Host", "Port", "ProvisioningState", "Recipe", "ResourceProvisioning", "Resources", "Secrets", "Status", "Username"}},
		{dsv20231001.RedisCacheProperties{}, []string{"Application", "Environment", "Host", "Port", "ProvisioningState", "Recipe", "ResourceProvisioning", "Resources", "Secrets", "Status", "TLS", "Username"}},
		{dsv20231001.SQLDatabaseProperties{}, []string{"Application", "Database", "Environment", "Port", "ProvisioningState", "Recipe", "ResourceProvisioning", "Resources", "Secrets", "Server", "Status", "Username"}},
		{msgv20231001.RabbitMQQueueProperties{}, []string{"Application", "Environment", "Host", "Port", "ProvisioningState", "Queue", "Recipe", "ResourceProvisioning", "Resources", "Secrets", "Status", "TLS", "Username", "VHost"}},
		{corev20250801.ApplicationProperties{}, []string{"Environment", "ProvisioningState", "Status"}},
		{corev20250801.EnvironmentProperties{}, []string{"BicepSettings", "ProvisioningState", "Providers", "RecipePacks", "RecipeParameters", "Simulated", "TerraformSettings"}},
		{corev20250801.BicepSettingsProperties{}, []string{"ProvisioningState", "ReferencedBy", "RegistryAuthentications"}},
		{corev20250801.BicepRegistryAuthentication{}, []string{"AuthenticationMethod", "AwsIamRoleArn", "AzureWiClientID", "AzureWiTenantID", "BasicAuthSecretID"}},
		{corev20250801.TerraformSettingsProperties{}, []string{"Backend", "Env", "ProvisioningState", "ReferencedBy", "Terraformrc"}},
		{corev20250801.TerraformrcConfig{}, []string{"Credentials", "ProviderInstallation"}},
		{corev20250801.TerraformCredentialConfig{}, []string{"Secret"}},
		{corev20250801.RecipePackProperties{}, []string{"ProvisioningState", "Recipes", "ReferencedBy"}},
		{corev20250801.RecipeDefinition{}, []string{"Kind", "Outputs", "Parameters", "PlainHTTP", "Source"}},
	}
	for _, tt := range tests {
		typ := reflect.TypeOf(tt.model)
		t.Run(typ.String(), func(t *testing.T) {
			t.Parallel()
			got := make([]string, 0, typ.NumField())
			for i := range typ.NumField() {
				got = append(got, typ.Field(i).Name)
			}
			require.ElementsMatch(t, tt.fields, got)
		})
	}
}
