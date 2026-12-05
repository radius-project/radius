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
	routeUnknown         routeFamily = iota
	routeDiscovery                   // /, /version, /openapi/v2, /openapi/v3
	routePlanes                      // /planes, /planes/{type}
	routePlane                       // /planes/{type}/{name}
	routeMetadata                    // radius providers summaries and System.Resources
	routeResourceGroup               // radius resourceGroups collection, group, and group resources list
	routeRadiusResource              // radius plane- and group-scoped provider routes
	routeAWSCredential               // exact System.AWS credential collection and items
	routeAzureCredential             // exact System.Azure credential collection and items
	routeAWSResource                 // aws accounts/... resources
	routeAzureProxy                  // azure plane proxy
	routeExecutionStatus             // execution API status
	routeExecutionNested             // execution API nested record issuance
	routeExecutionWork               // execution API child operations and worker leases
)

var (
	readMethods  = []string{http.MethodGet, http.MethodHead}
	writeMethods = []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodPost}
	postOnly     = []string{http.MethodPost}
)

// componentStandingPermissions is the static allow list of routes each verified
// internal component may call on UCP. It reflects the UCP calls each component
// makes today. Components and routes not listed are denied.
var componentStandingPermissions = map[string]map[routeFamily][]string{
	"applications-rp": {
		routeDiscovery: readMethods, routeMetadata: readMethods, routeResourceGroup: readMethods,
		routeAWSCredential: readMethods, routeAzureCredential: readMethods, routeRadiusResource: writeMethods, routeAWSResource: writeMethods,
		routeExecutionStatus: readMethods, routeExecutionWork: postOnly,
	},
	"dynamic-rp": {
		routeDiscovery: readMethods, routeMetadata: readMethods, routeResourceGroup: readMethods,
		routeAWSCredential: readMethods, routeAzureCredential: readMethods, routeRadiusResource: writeMethods, routeAWSResource: writeMethods,
		routeExecutionStatus: readMethods, routeExecutionWork: postOnly,
	},
	"controller": {
		routeDiscovery:      readMethods,
		routeMetadata:       readMethods,
		routeResourceGroup:  {http.MethodGet, http.MethodHead, http.MethodPut},
		routeRadiusResource: writeMethods,
	},
	"bicep-de": {
		routeDiscovery: readMethods, routeMetadata: readMethods, routeResourceGroup: readMethods,
		// ARM_AUTH_METHOD=UCPCredential reads the Azure credential through UCP.
		routeAzureCredential: readMethods,
		routeRadiusResource:  writeMethods, routeAWSResource: writeMethods, routeAzureProxy: writeMethods,
		routeExecutionStatus: readMethods, routeExecutionNested: postOnly, routeExecutionWork: postOnly,
	},
}

// ComponentAllowList denies verified internal components requests outside their
// standing permissions. The component comes only from the authenticated
// authz identity, so user ingress and unverified callers pass through unchanged.
// Off allows, DryRun logs authzWouldDeny, and Enforce returns 403 AuthorizationFailed.
func ComponentAllowList(mode authz.Mode, pathBase string) func(http.Handler) http.Handler {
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
			err := authz.Apply(r.Context(), mode, authz.Decision{
				Allowed: componentAllowed(identity.Component, family, r.Method),
				Code:    authz.CodeAuthorizationFailed,
				Action:  r.Method,
				Target:  path,
				Rule:    "componentStandingPermission/" + identity.Component,
			})
			if err == nil {
				next.ServeHTTP(w, r)
				return
			}
			writeComponentDenied(w, r, err)
		})
	}
}

func componentAllowed(component string, family routeFamily, method string) bool {
	for _, allowed := range componentStandingPermissions[component][family] {
		if method == allowed {
			return true
		}
	}
	return false
}

func writeComponentDenied(w http.ResponseWriter, r *http.Request, err error) {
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
}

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
