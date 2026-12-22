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
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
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
		{"/planes/radius/local/", routePlane},
		{"/planes/radius/local/providers", routeMetadata},
		{"/planes/radius/local/providers/System.Resources/resourceProviders/Radius.Data/resourceTypes/x", routeMetadata},
		{"/planes/radius/local/providers/Applications.Core/environments", routeRadiusResource},
		{"/planes/radius/local/resourcegroups/rg", routeResourceGroup},
		{"/planes/radius/local/resourceGroups/rg/resources", routeResourceGroup},
		{"/planes/radius/local/resourceGroups/rg/other", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c", routeRadiusResource},
		{"/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/d", routeRadiusDeployment},
		{"/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/d/operations", routeRadiusResource},
		{"/planes/radius/local/other", routeUnknown},
		{"/planes/aws/aws/providers/System.AWS/credentials/default", routeAWSCredential},
		{"/planes/aws/aws/providers/system.aws/credentials/default", routeUnknown},
		{"/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/:get", routeAWSResource},
		{"/planes/azure/azurecloud/providers/System.Azure/credentials", routeAzureCredential},
		{"/planes/azure/azurecloud/Providers/System.Azure/credentials/default", routeUnknown},
		{"/planes/azure/azurecloud/providers/System%2EAzure/credentials/default", routeUnknown},
		{"/planes/azure/azurecloud/providers/System.Azure/credentials/default/extra", routeUnknown},
		{"/planes/azure/azurecloud/subscriptions/s/providers/Microsoft.Test/resources/one", routeAzureProxy},
		{"/planes/kubernetes/local/anything", routeUnknown},
		{"/providers/Radius.Core/whoami", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/../../../../planes", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/a%2Fb/x", routeUnknown},
		{"/planes/radius/local/resourceGroups/rg/providers/%zz/x", routeUnknown},
		{"/planes//radius/local", routeUnknown},
		{"/internal/execution/status", routeExecutionStatus},
		{"/internal/execution/records/r1/nested", routeExecutionNested},
		{"/internal/execution/operations/children", routeExecutionWork},
		{"/internal/execution/leases/claim", routeExecutionWork},
		{"/internal/execution/leases/other", routeUnknown},
		{"/internal/execution/records", routeUnknown},
		{"/internal/execution/sources/issue", routeExecutionSource},
		{"/internal/execution/sources", routeUnknown},
		{"/internal/execution/sources/issue/x", routeUnknown},
		{"/internal/execution/sources/delete", routeExecutionSource},
		{"/internal/execution/sources/delete/x", routeUnknown},
		{"/internal/execution/sources/prune", routeExecutionSource},
		{"/internal/execution/sources/prune/x", routeUnknown},
		{"/internal/execution/sources/revoke", routeUnknown},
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
	)
	tests := []struct {
		component string
		method    string
		path      string
		allowed   bool
	}{
		{"applications-rp", http.MethodPut, rgResource, true},
		{"applications-rp", http.MethodGet, metadata, true},
		{"applications-rp", http.MethodPut, metadata, false},
		{"applications-rp", http.MethodGet, awsCred, true},
		{"applications-rp", http.MethodPut, awsCred, false},
		{"applications-rp", http.MethodDelete, awsRes, true},
		{"applications-rp", http.MethodPut, rg, false},
		{"applications-rp", http.MethodPut, azureRes, false},
		{"applications-rp", http.MethodGet, "/planes/radius/local", false},
		{"controller", http.MethodPut, rgResource, false},
		{"controller", http.MethodDelete, rgResource, false},
		{"controller", http.MethodGet, rgResource, true},
		{"controller", http.MethodPut, rg, false},
		{"controller", http.MethodGet, rg, true},
		{"controller", http.MethodDelete, rg, false},
		{"controller", http.MethodPut, rg + "/providers/Microsoft.Resources/deployments/d", false},
		{"controller", http.MethodDelete, rg + "/providers/Microsoft.Resources/deployments/d", false},
		{"bicep-de", http.MethodPut, rg + "/providers/Microsoft.Resources/deployments/d", true},
		{"applications-rp", http.MethodPut, rg + "/providers/Microsoft.Resources/deployments/d", true},
		{"controller", http.MethodPut, awsRes, false},
		{"bicep-de", http.MethodGet, "/version", true},
		{"bicep-de", http.MethodPut, azureRes, true},
		{"bicep-de", http.MethodPost, awsRes + "/:get", true},
		{"bicep-de", http.MethodGet, "/planes", false},
		{"bicep-de", http.MethodGet, awsCred, false},
		{"bicep-de", http.MethodGet, azureCred, true},
		{"bicep-de", http.MethodPut, azureCred, false},
		{"bicep-de", http.MethodOptions, rgResource, false},
		{"ucp", http.MethodGet, rgResource, false},
		{"unknown", http.MethodGet, "/version", false},
		{"applications-rp", http.MethodPost, "/internal/execution/leases/claim", true},
		{"applications-rp", http.MethodGet, "/internal/execution/status", true},
		{"applications-rp", http.MethodPost, "/internal/execution/records/r1/nested", false},
		{"dynamic-rp", http.MethodPost, "/internal/execution/operations/children", true},
		{"bicep-de", http.MethodPost, "/internal/execution/records/r1/nested", true},
		{"bicep-de", http.MethodGet, "/internal/execution/leases/claim", false},
		{"controller", http.MethodPost, "/internal/execution/leases/claim", false},
		{"controller", http.MethodPost, "/internal/execution/sources/issue", true},
		{"controller", http.MethodGet, "/internal/execution/sources/issue", false},
		{"controller", http.MethodPost, "/internal/execution/records/r1/nested", false},
		{"controller", http.MethodPost, "/internal/execution/operations/children", false},
		{"controller", http.MethodGet, rg + "/providers/Microsoft.Resources/deployments/d", true},
		{"controller", http.MethodGet, "/planes/radius/local/providers/Microsoft.Resources/locations/global/operationStatuses/op", true},
		{"applications-rp", http.MethodPost, "/internal/execution/sources/issue", false},
		{"dynamic-rp", http.MethodPost, "/internal/execution/sources/issue", false},
		{"bicep-de", http.MethodPost, "/internal/execution/sources/issue", false},
		{"controller", http.MethodPost, "/internal/execution/sources/delete", true},
		{"controller", http.MethodDelete, "/internal/execution/sources/delete", false},
		{"applications-rp", http.MethodPost, "/internal/execution/sources/delete", false},
		{"dynamic-rp", http.MethodPost, "/internal/execution/sources/delete", false},
		{"bicep-de", http.MethodPost, "/internal/execution/sources/delete", false},
		{"controller", http.MethodPost, "/internal/execution/sources/prune", true},
		{"controller", http.MethodGet, "/internal/execution/sources/prune", false},
		{"applications-rp", http.MethodPost, "/internal/execution/sources/prune", false},
		{"dynamic-rp", http.MethodPost, "/internal/execution/sources/prune", false},
	}
	for _, tt := range tests {
		t.Run(tt.component+" "+tt.method+" "+tt.path, func(t *testing.T) {
			t.Parallel()
			request := withComponent(httptest.NewRequest(tt.method, allowListPathBase+tt.path, nil), tt.component)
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

func Test_ComponentAllowList_ControllerSourceRecord(t *testing.T) {
	t.Parallel()
	const deployment = "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/d"
	tests := []struct {
		name      string
		component string
		method    string
		path      string
		records   []string
		allowed   bool
	}{
		{name: "deployment put with one record", component: "controller", method: http.MethodPut, path: deployment, records: []string{"r1"}, allowed: true},
		{name: "deployment put without record", component: "controller", method: http.MethodPut, path: deployment},
		{name: "deployment put with two records", component: "controller", method: http.MethodPut, path: deployment, records: []string{"r1", "r2"}},
		{name: "deployment get without record", component: "controller", method: http.MethodGet, path: deployment, allowed: true},
		{name: "resource put with record", component: "controller", method: http.MethodPut,
			path: "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c", records: []string{"r1"}},
		{name: "group put with record", component: "controller", method: http.MethodPut, path: "/planes/radius/local/resourceGroups/rg", records: []string{"r1"}},
		{name: "engine deployment put without record", component: "bicep-de", method: http.MethodPut, path: deployment, allowed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			request := withComponent(httptest.NewRequest(tt.method, allowListPathBase+tt.path, nil), tt.component)
			for _, record := range tt.records {
				request.Header.Add(kubeauthz.RecordHeader, record)
			}
			response := serveAllowList(authz.ModeEnforce, request)
			if tt.allowed {
				require.Equal(t, http.StatusTeapot, response.Code)
				return
			}
			require.Equal(t, http.StatusForbidden, response.Code)
		})
	}
}

func Test_ComponentAllowList_ControllerMutationModes(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"/planes/radius/local/resourceGroups/rg",
		"/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/d",
	} {
		for mode, status := range map[authz.Mode]int{
			authz.ModeOff: http.StatusTeapot, authz.ModeDryRun: http.StatusTeapot, authz.ModeEnforce: http.StatusForbidden,
		} {
			t.Run(string(mode)+" "+path, func(t *testing.T) {
				t.Parallel()
				request := withComponent(httptest.NewRequest(http.MethodPut, allowListPathBase+path, nil), "controller")
				require.Equal(t, status, serveAllowList(mode, request).Code)
			})
		}
	}
}

func Test_ComponentAllowList_Modes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		mode      authz.Mode
		verified  bool
		status    int
		wouldDeny bool
		denied    bool
	}{
		{name: "off", mode: authz.ModeOff, verified: true, status: http.StatusTeapot},
		{name: "dryrun", mode: authz.ModeDryRun, verified: true, status: http.StatusTeapot, wouldDeny: true},
		{name: "enforce", mode: authz.ModeEnforce, verified: true, status: http.StatusForbidden, denied: true},
		{name: "invalid mode", mode: authz.Mode("bogus"), verified: true, status: http.StatusServiceUnavailable},
		{name: "user ingress", mode: authz.ModeEnforce, status: http.StatusTeapot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.DebugLevel)
			request := httptest.NewRequest(http.MethodGet, allowListPathBase+"/planes", nil)
			request = request.WithContext(logr.NewContext(request.Context(), zapr.NewLogger(zap.New(core))))
			if tt.verified {
				request = withComponent(request, "controller")
			}
			response := serveAllowList(tt.mode, request)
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

func withComponent(request *http.Request, component string) *http.Request {
	return request.WithContext(authz.WithIdentity(request.Context(), authz.Identity{Component: component, Namespace: "radius-system"}))
}

func serveAllowList(mode authz.Mode, request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	ComponentAllowList(mode, allowListPathBase, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})).ServeHTTP(response, request)
	return response
}

func Test_ComponentAllowList_PreviewedRequest(t *testing.T) {
	t.Parallel()
	const group = "/planes/radius/local/resourceGroups/rg"
	tests := []struct {
		name      string
		mode      authz.Mode
		covered   bool
		status    int
		wouldDeny bool
		denied    bool
	}{
		{name: "dryrun covered", mode: authz.ModeDryRun, covered: true, status: http.StatusTeapot},
		{name: "dryrun uncovered", mode: authz.ModeDryRun, status: http.StatusTeapot, wouldDeny: true},
		{name: "enforce ignores coverage", mode: authz.ModeEnforce, covered: true, status: http.StatusForbidden, denied: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.DebugLevel)
			request := httptest.NewRequest(http.MethodPut, allowListPathBase+group, nil)
			request = withComponent(request.WithContext(logr.NewContext(request.Context(), zapr.NewLogger(zap.New(core)))), "controller")
			var asked []string
			previewed := func(component string, req *http.Request, path string) bool {
				asked = append(asked, component+" "+req.Method+" "+path)
				return tt.covered
			}
			response := httptest.NewRecorder()
			ComponentAllowList(tt.mode, allowListPathBase, previewed)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusTeapot)
			})).ServeHTTP(response, request)
			require.Equal(t, tt.status, response.Code)
			var wouldDeny, denied bool
			for _, entry := range logs.All() {
				fields := entry.ContextMap()
				wouldDeny = wouldDeny || fields[authz.LogFieldWouldDeny] == true
				denied = denied || fields[authz.LogFieldDenied] == true
			}
			require.Equal(t, tt.wouldDeny, wouldDeny)
			require.Equal(t, tt.denied, denied)
			if tt.mode == authz.ModeDryRun {
				require.Equal(t, []string{"controller PUT " + group}, asked)
			} else {
				require.Empty(t, asked)
			}
		})
	}
}
