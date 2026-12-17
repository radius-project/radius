// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package authorization

import (
	"errors"
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// RuleVerifiedCaller names caller admission decisions.
	RuleVerifiedCaller = "verifiedCaller"
	// RuleVerifiedCallerObserveOnly names caller admission decisions made while
	// ObserveOnly is configured, so logs distinguish that compatibility setting.
	RuleVerifiedCallerObserveOnly = RuleVerifiedCaller + "/observeOnly"
)

// CallerAdmissionOptions configures how UCP treats requests that carry neither a
// verified request-header identity nor a verified Radius component identity.
type CallerAdmissionOptions struct {
	// ObserveOnly logs would-deny decisions in enforce mode instead of rejecting.
	// Use it only while an in-cluster caller, such as a deployment engine image
	// without internal authentication, cannot present a component credential.
	ObserveOnly bool `yaml:"observeOnly,omitempty"`
}

// RequireVerifiedCaller admits business requests only from callers verified by
// the request-header authenticator or by component token authentication. It
// must run inside RequestHeaderAuthenticator.Middleware. Kubernetes discovery,
// OpenAPI and version documents stay public so probes and API aggregation keep
// working. Off allows, DryRun logs authzWouldDeny, and Enforce returns 401
// unless options.ObserveOnly downgrades it to DryRun. With ObserveOnly, decisions
// use RuleVerifiedCallerObserveOnly in every mode.
func RequireVerifiedCaller(mode authz.Mode, pathBase string, options CallerAdmissionOptions) func(http.Handler) http.Handler {
	rule := RuleVerifiedCaller
	if options.ObserveOnly {
		rule = RuleVerifiedCallerObserveOnly
		if mode == authz.ModeEnforce {
			mode = authz.ModeDryRun
		}
	}
	public := map[string]bool{pathBase + "/version": true}
	if pathBase != "" {
		public[pathBase] = true
		public["/openapi/v2"] = true
		public["/openapi/v3"] = true
	}
	return func(next http.Handler) http.Handler {
		if mode == authz.ModeOff {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if verifiedCaller(r) || (r.Method == http.MethodGet && public[r.URL.EscapedPath()]) {
				next.ServeHTTP(w, r)
				return
			}
			err := authz.Apply(r.Context(), mode, authz.Decision{
				Code:   v1.CodeInvalidAuthenticationInfo,
				Action: r.Method,
				Target: RedactTarget(r.URL.Path),
				Rule:   rule,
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
						logger.Error(werr, "Failed to write authentication error response")
					}
					return
				}
			}
			logger.Error(err, "Failed to admit caller")
			writeAuthorizationUnavailable(w, r)
		})
	}
}

func verifiedCaller(r *http.Request) bool {
	if _, ok := IdentityFromContext(r.Context()); ok {
		return true
	}
	_, ok := authz.IdentityFromContext(r.Context())
	return ok
}
