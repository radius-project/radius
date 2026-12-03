// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package authorization

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/radius-project/radius/pkg/authz"
)

const allowListPathBase = "/apis/api.ucp.dev/v1alpha3"

func Test_classifyComponentRoute(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want routeFamily
	}{
		{"/", routeDiscovery},
		{"/version", routeDiscovery},
		{"/openapi/v2", routeDiscovery},
		{"/planes", routePlanes},
		{"/planes/radius", routePlanes},
		{"/planes/radius/local", routePlane},
		{"/planes/radius/local/", routePlane},
		{"/planes/radius/local/providers", routeMetadata},
		{"/planes/radius/local/providers/Applications.Core", routeMetadata},
		{"/planes/radius/local/providers/System.Resources/resourceProviders/Radius.Data/resourceTypes/x", routeMetadata},
		{"/planes/radius/local/providers/Applications.Core/environments", routeRadiusResource},
		{"/planes/radius/local/resourceGroups", routeResourceGroup},
		{"/planes/radius/local/resourcegroups/rg", routeResourceGroup},
		{"/planes/radius/local/resourceGroups/rg/resources", routeResourceGroup},
		{"/planes/radius/local/resourceGroups/rg/other", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c", routeRadiusResource},
		{"/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/d", routeRadiusResource},
		{"/planes/radius/local/other", routeUnknown},
		{"/planes/aws/aws/providers/System.AWS/credentials/default", routeAWSCredential},
		{"/planes/aws/aws/providers/system.aws/credentials/default", routeUnknown},
		{"/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/:get", routeAWSResource},
		{"/planes/aws/aws/providers/Other/things", routeUnknown},
		{"/planes/azure/azurecloud/providers/System.Azure/credentials", routeAzureCredential},
		{"/planes/azure/azurecloud/providers/System.Azure/credentials/default", routeAzureCredential},
		{"/planes/azure/azurecloud/Providers/System.Azure/credentials/default", routeUnknown},
		{"/planes/azure/azurecloud/providers/System%2EAzure/credentials/default", routeUnknown},
		{"/planes/azure/azurecloud/providers/System.Azure/credentials/default/extra", routeUnknown},
		{"/planes/azure/azurecloud/providers/System.Azure/other", routeUnknown},
		{"/planes/azure/azurecloud/subscriptions/s/providers/Microsoft.Test/resources/one", routeAzureProxy},
		{"/planes/kubernetes/local/anything", routeUnknown},
		{"/providers/Radius.Core/whoami", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/../../../../planes", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/%2E%2E/x", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/a%2Fb/x", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/%zz/x", routeUnknown},
		{"/planes//radius/local", routeUnknown},
		{"/internal/execution/status", routeExecutionStatus},
		{"/internal/execution/records/r1/nested", routeExecutionNested},
		{"/internal/execution/operations/children", routeExecutionWork},
		{"/internal/execution/leases/claim", routeExecutionWork},
		{"/internal/execution/leases/complete", routeExecutionWork},
		{"/internal/execution/leases/other", routeUnknown},
		{"/internal/execution/records", routeUnknown},
		{"/internal/execution/records/r1/nested/x", routeUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			require.Equal(t, tt.want, classifyComponentRoute(tt.path))
		})
	}
}

func Test_ComponentAllowList(t *testing.T) {
	t.Parallel()
	const (
		rgResource = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c"
		rg         = "/planes/radius/local/resourceGroups/rg"
		metadata   = "/planes/radius/local/providers/System.Resources/resourceProviders/Radius.Data"
		awsRes     = "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/one"
		awsCred    = "/planes/aws/aws/providers/System.AWS/credentials/default"
		azureCred  = "/planes/azure/azurecloud/providers/System.Azure/credentials/default"
		azureRes   = "/planes/azure/azurecloud/subscriptions/s/providers/Microsoft.Test/resources/one"
		plane      = "/planes/radius/local"
	)
	tests := []struct {
		component string
		method    string
		path      string
		allowed   bool
	}{
		{"applications-rp", http.MethodPut, rgResource, true},
		{"applications-rp", http.MethodPost, rgResource + "/listSecrets", true},
		{"applications-rp", http.MethodGet, metadata, true},
		{"applications-rp", http.MethodGet, awsCred, true},
		{"applications-rp", http.MethodPut, awsCred, false},
		{"applications-rp", http.MethodDelete, awsRes, true},
		{"applications-rp", http.MethodPut, metadata, false},
		{"applications-rp", http.MethodPut, rg, false},
		{"applications-rp", http.MethodPut, azureRes, false},
		{"applications-rp", http.MethodGet, plane, false},
		{"dynamic-rp", http.MethodGet, rgResource, true},
		{"dynamic-rp", http.MethodGet, "/planes", false},
		{"controller", http.MethodPut, rgResource, true},
		{"controller", http.MethodGet, rg, true},
		{"controller", http.MethodPut, rg, true},
		{"controller", http.MethodDelete, rg, false},
		{"controller", http.MethodGet, metadata, true},
		{"controller", http.MethodPut, metadata, false},
		{"controller", http.MethodPut, awsRes, false},
		{"bicep-de", http.MethodGet, "/version", true},
		{"bicep-de", http.MethodPut, azureRes, true},
		{"bicep-de", http.MethodPost, awsRes + "/:get", true},
		{"bicep-de", http.MethodGet, "/planes", false},
		{"bicep-de", http.MethodGet, awsCred, false},
		{"bicep-de", http.MethodGet, azureCred, true},
		{"bicep-de", http.MethodPut, azureCred, false},
		{"applications-rp", http.MethodGet, azureCred, true},
		{"applications-rp", http.MethodGet, azureCred + "/extra", false},
		{"dynamic-rp", http.MethodGet, "/planes/azure/azurecloud/Providers/System.Azure/credentials/default", false},
		{"bicep-de", http.MethodOptions, rgResource, false},
		{"ucp", http.MethodGet, rgResource, false},
		{"unknown", http.MethodGet, "/version", false},
		{"applications-rp", http.MethodGet, "/planes/identity/local", false},
		{"applications-rp", http.MethodPost, "/internal/execution/leases/claim", true},
		{"applications-rp", http.MethodGet, "/internal/execution/status", true},
		{"applications-rp", http.MethodPost, "/internal/execution/records/r1/nested", false},
		{"dynamic-rp", http.MethodPost, "/internal/execution/operations/children", true},
		{"bicep-de", http.MethodPost, "/internal/execution/records/r1/nested", true},
		{"bicep-de", http.MethodPost, "/internal/execution/leases/extend", true},
		{"bicep-de", http.MethodGet, "/internal/execution/leases/claim", false},
		{"controller", http.MethodPost, "/internal/execution/leases/claim", false},
		{"controller", http.MethodGet, "/internal/execution/status", false},
		{"ucp", http.MethodPost, "/internal/execution/leases/claim", false},
	}
	for _, tt := range tests {
		t.Run(tt.component+" "+tt.method+" "+tt.path, func(t *testing.T) {
			t.Parallel()
			request := httptest.NewRequest(tt.method, allowListPathBase+tt.path, nil)
			request = request.WithContext(authz.WithIdentity(request.Context(), authz.Identity{Component: tt.component, Namespace: "radius-system"}))
			response := serveAllowList(authz.ModeEnforce, request)
			if tt.allowed {
				require.Equal(t, http.StatusTeapot, response.Code)
				return
			}
			require.Equal(t, http.StatusForbidden, response.Code)
			var body struct {
				Error struct{ Code string } `json:"error"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.Equal(t, authz.CodeAuthorizationFailed, body.Error.Code)
		})
	}
}

func Test_ComponentAllowList_Modes(t *testing.T) {
	t.Parallel()
	denied := func(ctx *http.Request) *http.Request {
		return ctx.WithContext(authz.WithIdentity(ctx.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"}))
	}
	tests := []struct {
		name      string
		mode      authz.Mode
		request   func(*http.Request) *http.Request
		status    int
		wouldDeny bool
		denied    bool
	}{
		{name: "off", mode: authz.ModeOff, request: denied, status: http.StatusTeapot},
		{name: "dryrun", mode: authz.ModeDryRun, request: denied, status: http.StatusTeapot, wouldDeny: true},
		{name: "enforce", mode: authz.ModeEnforce, request: denied, status: http.StatusForbidden, denied: true},
		{name: "user ingress", mode: authz.ModeEnforce, request: func(r *http.Request) *http.Request { return r }, status: http.StatusTeapot},
		{name: "spoofed identity headers", mode: authz.ModeEnforce, request: func(r *http.Request) *http.Request {
			r.Header.Set("X-Remote-User", "system:serviceaccount:radius-system:controller")
			r.Header.Set("X-Radius-Component", "controller")
			return r.WithContext(authz.WithoutIdentity(authz.WithIdentity(r.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})))
		}, status: http.StatusTeapot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.DebugLevel)
			request := httptest.NewRequest(http.MethodGet, allowListPathBase+"/planes", nil)
			request = request.WithContext(logr.NewContext(request.Context(), zapr.NewLogger(zap.New(core))))
			response := serveAllowList(tt.mode, tt.request(request))
			require.Equal(t, tt.status, response.Code)
			var wouldDeny, denied bool
			for _, entry := range logs.All() {
				fields := entry.ContextMap()
				wouldDeny = wouldDeny || fields[authz.LogFieldWouldDeny] == true
				denied = denied || fields[authz.LogFieldDenied] == true
			}
			require.Equal(t, tt.wouldDeny, wouldDeny)
			require.Equal(t, tt.denied, denied)
		})
	}
}

func serveAllowList(mode authz.Mode, request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	ComponentAllowList(mode, allowListPathBase)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})).ServeHTTP(response, request)
	return response
}
