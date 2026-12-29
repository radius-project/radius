// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package authorization

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// routeFamily groups UCP routes for internal component standing permissions.
type routeFamily int

const (
	routeUnknown          routeFamily = iota
	routeDiscovery                    // /, /version, /openapi/v2, /openapi/v3
	routePlanes                       // /planes, /planes/{type}
	routePlane                        // /planes/{type}/{name}
	routeMetadata                     // radius providers summaries and System.Resources
	routeResourceGroup                // radius resourceGroups collection, group, and group resources list
	routeRadiusResource               // radius plane- and group-scoped provider routes
	routeAWSCredential                // exact System.AWS credential collection and items
	routeAzureCredential              // exact System.Azure credential collection and items
	routeAWSResource                  // aws accounts/... resources
	routeAzureProxy                   // azure plane proxy
	routeExecutionStatus              // execution API status
	routeExecutionNested              // execution API nested record issuance
	routeExecutionWork                // execution API child operations and worker leases
	routeExecutionSource              // execution API controller source issuance and deletion
	routeRadiusDeployment             // exact radius group-scoped Microsoft.Resources deployment; defaults to routeRadiusResource
)

var (
	readMethods  = []string{http.MethodGet, http.MethodHead}
	writeMethods = []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodPost}
	postOnly     = []string{http.MethodPost}
)

// resourceProviderPermissions are shared by applications-rp and dynamic-rp.
var resourceProviderPermissions = map[routeFamily][]string{
	routeDiscovery: readMethods, routeMetadata: readMethods, routeResourceGroup: readMethods,
	routeAWSCredential: readMethods, routeAzureCredential: readMethods, routeRadiusResource: writeMethods, routeAWSResource: writeMethods,
	routeExecutionStatus: readMethods, routeExecutionWork: postOnly,
}

// componentStandingPermissions is the static allow list of routes each verified
// internal component may call on UCP. It reflects the UCP calls each component
// makes today. Components and routes not listed are denied.
var componentStandingPermissions = map[string]map[routeFamily][]string{
	"applications-rp": resourceProviderPermissions,
	"dynamic-rp":      resourceProviderPermissions,
	"controller": {
		// The controller has no standing Radius write. Its only mutation is a
		// deployment PUT under a source record (see sourceRecordRoutes); UCP
		// creates the source's mapped resource group during issuance. It polls
		// through routeRadiusResource and makes no engine callbacks.
		routeDiscovery: readMethods, routeMetadata: readMethods, routeRadiusResource: readMethods,
		routeResourceGroup: readMethods, routeRadiusDeployment: {http.MethodGet, http.MethodHead, http.MethodPut},
		routeExecutionSource: postOnly,
	},
	"bicep-de": {
		routeDiscovery: readMethods, routeMetadata: readMethods, routeResourceGroup: readMethods,
		// ARM_AUTH_METHOD=UCPCredential reads the Azure credential through UCP.
		routeAzureCredential: readMethods,
		routeRadiusResource:  writeMethods, routeAWSResource: writeMethods, routeAzureProxy: writeMethods,
		routeExecutionStatus: readMethods, routeExecutionNested: postOnly, routeExecutionWork: postOnly,
	},
}

// sourceRecordHeader is the execution record header (kubeauthz.RecordHeader).
// It is repeated here because importing pkg/authz/kubernetes would create an
// import cycle for pkg/authz/execution's tests.
const sourceRecordHeader = "X-Radius-Execution-Record"

// sourceRecordRoutes are the route families where a component's mutations
// must name exactly one execution record. The execution runtime verifies the
// record; this only refuses a mutation that names none.
var sourceRecordRoutes = map[string]routeFamily{"controller": routeRadiusDeployment}

// standingPermission reports whether component may call method on family. A
// component without an explicit routeRadiusDeployment entry keeps its
// routeRadiusResource permissions for deployments.
func standingPermission(component string, family routeFamily, req *http.Request) bool {
	permissions := componentStandingPermissions[component]
	methods, ok := permissions[family]
	if !ok && family == routeRadiusDeployment {
		methods = permissions[routeRadiusResource]
	}
	if !slices.Contains(methods, req.Method) {
		return false
	}
	if bound, ok := sourceRecordRoutes[component]; ok && bound == family &&
		req.Method != http.MethodGet && req.Method != http.MethodHead {
		return len(req.Header.Values(sourceRecordHeader)) == 1
	}
	return true
}

// ComponentAllowList denies verified internal components requests outside their
// standing permissions. The component comes only from the authenticated
// authz identity, so user ingress and unverified callers pass through unchanged.
// Off allows, DryRun logs authzWouldDeny, and Enforce returns 403 AuthorizationFailed.
// In DryRun only, a non-nil previewed reports whether a successful execution
// preview covers a request that lacks a record; that request is logged as
// previewed instead of a would-deny. previewed never affects Enforce.
func ComponentAllowList(mode authz.Mode, pathBase string, previewed PreviewedRequest) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			identity, ok := authz.IdentityFromContext(r.Context())
			if !ok || mode == authz.ModeOff {
				next.ServeHTTP(w, r)
				return
			}
			// chi routes on the escaped path, so classify that representation.
			path, mounted := MountedRequestPath(r.URL.EscapedPath(), pathBase)
			family := routeUnknown
			if mounted {
				family = classifyComponentRoute(path)
			}
			allowed := standingPermission(identity.Component, family, r)
			if !allowed && mode == authz.ModeDryRun && mounted && previewed != nil && previewed(identity.Component, r, path) {
				ucplog.FromContextOrDiscard(r.Context()).Info("Execution preview covers request",
					"component", identity.Component, "method", r.Method, "target", path)
				next.ServeHTTP(w, r)
				return
			}
			err := authz.Apply(r.Context(), mode, authz.Decision{
				Allowed: allowed,
				Code:    authz.CodeAuthorizationFailed,
				Action:  r.Method,
				Target:  path,
				Rule:    "componentStandingPermission/" + identity.Component,
				Caller:  identity.String(),
			})
			if err == nil {
				next.ServeHTTP(w, r)
				return
			}
			logger := ucplog.FromContextOrDiscard(r.Context())
			var denied *authz.DeniedError
			if errors.As(err, &denied) {
				if response, rerr := denied.Response(); rerr == nil {
					if werr := response.Apply(r.Context(), w, r); werr != nil {
						logger.Error(werr, "Failed to write authorization error response")
					}
					return
				}
			}
			logger.Error(err, "Failed to authorize internal component request")
			writeAuthorizationUnavailable(w, r)
		})
	}
}

// PreviewedRequest reports whether a successful DryRun execution preview
// covers a verified component's request that lacks an execution record. path
// is the request's escaped path without the server's path base. It may read
// req's body but must leave it forwardable.
type PreviewedRequest func(component string, req *http.Request, path string) bool

// classifyComponentRoute maps an escaped, mounted path to a route family.
// Ambiguous paths (bad escapes, empty, dot, or encoded-slash segments) are unknown.
func classifyComponentRoute(path string) routeFamily {
	path = strings.TrimPrefix(path, "/")
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		return routeDiscovery
	}
	segments := strings.Split(path, "/")
	escaped := slices.Clone(segments)
	for i, segment := range segments {
		unescaped, err := url.PathUnescape(segment)
		if err != nil || unescaped == "" || unescaped == "." || unescaped == ".." || strings.Contains(unescaped, "/") {
			return routeUnknown
		}
		segments[i] = strings.ToLower(unescaped)
	}

	switch {
	case len(segments) == 1 && segments[0] == "version":
		return routeDiscovery
	case len(segments) == 2 && segments[0] == "openapi" && (segments[1] == "v2" || segments[1] == "v3"):
		return routeDiscovery
	case len(segments) >= 2 && segments[0] == "internal" && segments[1] == "execution":
		return classifyExecutionRoute(segments[2:])
	case segments[0] != "planes":
		return routeUnknown
	case len(segments) <= 2:
		return routePlanes
	case len(segments) == 3:
		return routePlane
	}

	rest := segments[3:]
	switch segments[1] {
	case "radius":
		return classifyRadiusRoute(rest)
	case "aws":
		if isCredentialRoute(escaped[3:], "System.AWS") {
			return routeAWSCredential
		}
		if rest[0] == "accounts" {
			return routeAWSResource
		}
	case "azure":
		if isCredentialRoute(escaped[3:], "System.Azure") {
			return routeAzureCredential
		}
		if !(rest[0] == "providers" && len(rest) > 1 && rest[1] == "system.azure") {
			return routeAzureProxy
		}
	}
	return routeUnknown
}

// classifyExecutionRoute classifies the execution API routes mounted by execution.Runtime.Mount.
func classifyExecutionRoute(rest []string) routeFamily {
	switch {
	case len(rest) == 1 && rest[0] == "status":
		return routeExecutionStatus
	case len(rest) == 3 && rest[0] == "records" && rest[2] == "nested":
		return routeExecutionNested
	case len(rest) == 2 && rest[0] == "operations" && rest[1] == "children":
		return routeExecutionWork
	case len(rest) == 2 && rest[0] == "sources" && slices.Contains([]string{"issue", "delete", "prune"}, rest[1]):
		return routeExecutionSource
	case len(rest) == 2 && rest[0] == "leases" && slices.Contains([]string{"claim", "extend", "release", "complete"}, rest[1]):
		return routeExecutionWork
	}
	return routeUnknown
}

func classifyRadiusRoute(rest []string) routeFamily {
	switch rest[0] {
	case "providers":
		if len(rest) <= 2 || rest[1] == "system.resources" {
			return routeMetadata
		}
		return routeRadiusResource
	case "resourcegroups":
		if len(rest) <= 2 || (len(rest) == 3 && rest[2] == "resources") {
			return routeResourceGroup
		}
		if len(rest) == 6 && rest[2] == "providers" && rest[3] == "microsoft.resources" && rest[4] == "deployments" {
			return routeRadiusDeployment
		}
		if len(rest) > 3 && rest[2] == "providers" {
			return routeRadiusResource
		}
	}
	return routeUnknown
}

// isCredentialRoute matches the escaped segments chi routes to the local
// credential collection or item. Other spellings fall through to other handlers.
func isCredentialRoute(rest []string, namespace string) bool {
	return (len(rest) == 3 || len(rest) == 4) && rest[0] == "providers" && rest[1] == namespace && rest[2] == "credentials"
}
